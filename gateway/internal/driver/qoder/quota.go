//go:build linux

package qoder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"grock/gateway/internal/driver"
)

var _ driver.QuotaProvider = (*Driver)(nil)

const (
	// qoderQuotaTimeout is the maximum time spent waiting for the interactive
	// `/usage` panel to render.
	qoderQuotaTimeout = 10 * time.Second
	qoderQuietWindow  = 600 * time.Millisecond
)

// QueryQuota implements driver.QuotaProvider on *qoder.Driver. Qoder refuses
// `/usage` in non-interactive (`-p`) mode, so we drive the real TUI through a
// lightweight pure-Go PTY and scrape the rendered panel.
func (d *Driver) QueryQuota(ctx context.Context) (*driver.DriverQuota, error) {
	bin := strings.TrimSpace(d.Driver.QuotaBinary())
	if bin == "" {
		return nil, errors.New("qoder: quota binary is not configured")
	}
	raw, err := runQoderUsage(ctx, bin, d.Driver.QuotaDir(), d.Driver.QuotaEnv())
	if err != nil {
		return nil, err
	}
	quota, err := parseQoderUsage(raw)
	if err != nil {
		return nil, err
	}
	quota.DriverID = DriverID
	quota.Name = "Qoder CLI"
	quota.Supported = true
	quota.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	return quota, nil
}

// openPTY allocates a master/slave pseudoterminal pair via /dev/ptmx. It is
// intentionally dependency-free and CGO-free: only the kernel PTY interface
// and golang.org/x/sys/unix ioctls are used.
func openPTY(rows, cols uint16) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("qoder: open /dev/ptmx: %w", err)
	}
	cleanup := func() {
		_ = master.Close()
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("qoder: unlock pty: %w", err)
	}
	ptn, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("qoder: get pty number: %w", err)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("qoder: open %s: %w", slavePath, err)
	}
	ws := &unix.Winsize{Row: rows, Col: cols}
	if err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, ws); err != nil {
		_ = slave.Close()
		cleanup()
		return nil, nil, fmt.Errorf("qoder: set pty size: %w", err)
	}
	return master, slave, nil
}

// runQoderUsage starts `<bin> -i /usage` on a fresh PTY, waits for the usage
// panel, then terminates the entire child process group.
func runQoderUsage(ctx context.Context, bin, dir string, env []string) (string, error) {
	master, slave, err := openPTY(40, 120)
	if err != nil {
		return "", err
	}

	runCtx, cancel := context.WithTimeout(ctx, qoderQuotaTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, "-i", "/usage")
	if len(env) > 0 {
		cmd.Env = env
	}
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	// CommandContext only kills the direct child by default. Qoder may spawn
	// helpers, so always signal the whole session/process group.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return signalGroup(cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second

	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return "", fmt.Errorf("qoder: start %s: %w", bin, err)
	}
	// The child owns the slave now. Closing our copy makes master reads see
	// EOF once the child exits.
	_ = slave.Close()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	dataCh := make(chan []byte, 8)
	errCh := make(chan error, 1)
	readerStop := make(chan struct{})
	// Guarantee the reader can never leak if the panel finishes while it is
	// blocked handing us a chunk.
	defer close(readerStop)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				select {
				case dataCh <- chunk:
				case <-readerStop:
					return
				}
			}
			if err != nil {
				select {
				case errCh <- err:
				case <-readerStop:
				}
				return
			}
		}
	}()

	var out bytes.Buffer
	addonSeen := false
	quiet := time.NewTimer(time.Hour)
	if !quiet.Stop() {
		<-quiet.C
	}
	defer quiet.Stop()
	overall := time.NewTimer(qoderQuotaTimeout)
	defer overall.Stop()

	finished := false
	for !finished {
		select {
		case chunk := <-dataCh:
			out.Write(chunk)
			// Match against the de-ANSI'd text: the TUI separates label
			// words with cursor moves, so the raw byte stream never contains
			// a contiguous "Add-on Credits Used" run.
			text := stripANSI(out.String())
			if strings.Contains(text, "Add-on Credits Used") {
				addonSeen = true
			}
			if addonSeen {
				if strings.Contains(text, "Total Code Changes") || strings.Contains(text, "Esc back") {
					finished = true
					break
				}
				resetTimer(quiet, qoderQuietWindow)
			}
		case <-quiet.C:
			// Add-on row rendered and the TUI has gone quiet; some terminal
			// widths omit the footer hints, so this is the final fallback.
			if addonSeen {
				finished = true
			}
		case <-overall.C:
			finished = true
		case <-runCtx.Done():
			finished = true
		case <-errCh:
			// EOF means every byte read from the PTY is already queued;
			// drain the channel so a fast-exiting child cannot race us out
			// of its final panel.
			for {
				select {
				case chunk := <-dataCh:
					out.Write(chunk)
				default:
					finished = true
				}
				if finished {
					break
				}
			}
		}
	}

	// Ctrl-C twice mirrors the TUI's own quit chord; closing the master sends
	// SIGHUP to the foreground session as a belt-and-braces measure.
	_, _ = master.Write([]byte("\x1b\x03\x03"))
	_ = master.Close()
	if cmd.Process != nil {
		_ = signalGroup(cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-waitCh:
		case <-time.After(1200 * time.Millisecond):
			_ = signalGroup(cmd.Process.Pid, syscall.SIGKILL)
			select {
			case <-waitCh:
			case <-time.After(2 * time.Second):
			}
		}
	} else {
		select {
		case <-waitCh:
		default:
		}
	}

	result := out.String()
	if !strings.Contains(stripANSI(result), "Qoder Plan") && !addonSeen {
		if runCtx.Err() == context.DeadlineExceeded {
			return result, errors.New("qoder: timed out waiting for /usage output")
		}
		return result, errors.New("qoder: /usage produced no recognisable output")
	}
	return result, nil
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// signalGroup delivers sig to the child's whole process group (Setsid makes
// the child pid its own pgid).
func signalGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

var (
	planRe         = regexp.MustCompile(`(?is)Qoder\s*Plan\s*:\s*(.*?)\s*(?:Plan\s*Expires\s*At|Expires\s*At|Plan\s*Credits\s*Used|Add-on\s*Credits\s*Used|Org\s*Resource\s*Package|Total\s*Duration|Total\s*Code\s*Changes|$)`)
	expiresRe      = regexp.MustCompile(`(?is)Expires\s*At\s*:\s*(.*?)\s*(?:Plan\s*Credits\s*Used|Add-on\s*Credits\s*Used|Org\s*Resource\s*Package|Total\s*Duration|Total\s*Code\s*Changes|$)`)
	planCreditsRe  = regexp.MustCompile(`(?is)Plan\s*Credits\s*Used\s*:\s*([0-9]+(?:\.[0-9]+)?)\s*/\s*([0-9]+(?:\.[0-9]+)?)`)
	addonCreditsRe = regexp.MustCompile(`(?is)Add-on\s*Credits\s*Used\s*:\s*([0-9]+(?:\.[0-9]+)?)\s*/\s*([0-9]+(?:\.[0-9]+)?)`)
	orgPackageRe   = regexp.MustCompile(`(?is)Org\s*Resource\s*Package\s*:\s*(.*?)\s*(?:Total\s*Duration|Total\s*Code\s*Changes|$)`)
)

// stripANSI removes CSI/OSC escape sequences. Cursor-positioning sequences are
// rendered as a single space so the visual column layout survives (the Qoder
// TUI separates labels with cursor moves rather than literal spaces).
func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			break
		}
		switch s[i+1] {
		case '[': // CSI: ESC [ params final
			j := i + 2
			for j < len(s) && !(s[j] >= 0x40 && s[j] <= 0x7e) {
				j++
			}
			if j < len(s) {
				switch s[j] {
				case 'G', 'H', 'f', 'C', 'd':
					b.WriteByte(' ')
				case 'A', 'B', 'E', 'F':
					b.WriteByte('\n')
				}
				j++
			}
			i = j
		case ']': // OSC: terminated by BEL or ST
			j := i + 2
			for j < len(s) {
				if s[j] == 0x07 {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
		default:
			// Two-byte escape (charset designation, keypad modes, ...).
			i += 2
		}
	}
	return b.String()
}

// parseQoderUsage scrapes the rendered Usage Status panel.
func parseQoderUsage(raw string) (*driver.DriverQuota, error) {
	text := normalizeTerminalText(raw)
	quota := &driver.DriverQuota{Supported: true}

	if m := planRe.FindStringSubmatch(text); len(m) > 1 {
		quota.Plan = cleanValue(m[1])
	}
	expires := ""
	if m := expiresRe.FindStringSubmatch(text); len(m) > 1 {
		expires = cleanValue(m[1])
		if strings.EqualFold(expires, "N/A") || expires == "-" {
			expires = ""
		}
	}

	var buckets []driver.QuotaBucket
	if m := planCreditsRe.FindStringSubmatch(text); len(m) == 3 {
		used, _ := strconv.ParseFloat(m[1], 64)
		limit, _ := strconv.ParseFloat(m[2], 64)
		buckets = append(buckets, makeCreditBucket("plan-credits", "套餐额度", "plan", used, limit, expires))
	}
	if m := addonCreditsRe.FindStringSubmatch(text); len(m) == 3 {
		used, _ := strconv.ParseFloat(m[1], 64)
		limit, _ := strconv.ParseFloat(m[2], 64)
		buckets = append(buckets, makeCreditBucket("addon-credits", "加量额度", "addon", used, limit, ""))
	}
	if m := orgPackageRe.FindStringSubmatch(text); len(m) > 1 {
		org := cleanValue(m[1])
		if org != "" && !strings.EqualFold(org, "N/A") && org != "-" {
			buckets = append(buckets, driver.QuotaBucket{
				ID:     "org-resource-package",
				Group:  "Qoder",
				Label:  "组织资源包",
				Window: "plan",
				Detail: org,
			})
		}
	}

	if len(buckets) == 0 {
		return nil, errors.New("qoder: could not parse /usage panel")
	}
	quota.Buckets = buckets
	return quota, nil
}

func normalizeTerminalText(raw string) string {
	text := stripANSI(raw)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return text
}

func cleanValue(value string) string {
	value = strings.TrimSpace(value)
	if i := strings.IndexAny(value, "\r\n"); i >= 0 {
		value = value[:i]
	}
	value = strings.Trim(value, "│┃|")
	return strings.TrimSpace(value)
}

func makeCreditBucket(id, label, window string, used, limit float64, detail string) driver.QuotaBucket {
	remaining := math.Max(0, limit-used)
	b := driver.QuotaBucket{
		ID:        id,
		Label:     label,
		Window:    window,
		Used:      &used,
		Limit:     &limit,
		Remaining: &remaining,
		Unit:      "credits",
		Detail:    detail,
	}
	if limit > 0 {
		fraction := remaining / limit
		if fraction > 1 {
			fraction = 1
		}
		if fraction < 0 {
			fraction = 0
		}
		b.RemainingFraction = &fraction
	}
	return b
}
