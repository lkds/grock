package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"grock/gateway/internal/driver"
)

var _ driver.QuotaProvider = (*Driver)(nil)

// quotaTimeout bounds the two concurrent AGY quota probes.
const quotaTimeout = 15 * time.Second

// QuotaBinary returns the executable used for CLI quota probes. When the
// driver was configured with an explicit Command (the Qoder wrapper does
// this), the first argv element is used.
func (d *Driver) QuotaBinary() string {
	if len(d.cfg.Command) > 0 && strings.TrimSpace(d.cfg.Command[0]) != "" {
		return d.cfg.Command[0]
	}
	return d.cfg.Bin
}

// QuotaEnv returns the configured child environment. nil inherits os.Environ().
func (d *Driver) QuotaEnv() []string { return d.cfg.Env }

// QuotaDir returns the configured working directory for quota probes.
func (d *Driver) QuotaDir() string { return d.cfg.AllowedRoot }

// QueryQuota implements driver.QuotaProvider for Antigravity. It only runs
// for the AGY driver id; when this implementation is promoted into another
// driver (for example Qoder's embedded ACP transport) it reports unsupported.
func (d *Driver) QueryQuota(ctx context.Context) (*driver.DriverQuota, error) {
	if d.cfg.ID != "agy" {
		return nil, driver.ErrUnsupported
	}
	bin := strings.TrimSpace(d.QuotaBinary())
	if bin == "" {
		return nil, errors.New("agy: quota binary is not configured")
	}

	ctx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()

	type probeResult struct {
		raw []byte
		err error
	}
	probe := func(args ...string) probeResult {
		cmd := exec.CommandContext(ctx, bin, args...)
		if env := d.cfg.Env; len(env) > 0 {
			cmd.Env = env
		}
		if root := strings.TrimSpace(d.cfg.AllowedRoot); root != "" {
			cmd.Dir = root
		}
		raw, err := cmd.Output()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
				return probeResult{err: fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))}
			}
			return probeResult{err: err}
		}
		return probeResult{raw: raw}
	}

	usageCh := make(chan probeResult, 1)
	creditsCh := make(chan probeResult, 1)
	go func() { usageCh <- probe("-p", "/usage", "--output-format", "json") }()
	go func() { creditsCh <- probe("-p", "/credits", "--output-format", "json") }()

	usage := <-usageCh
	credits := <-creditsCh
	if usage.err != nil && credits.err != nil {
		return nil, fmt.Errorf("agy: usage: %v; credits: %w", usage.err, credits.err)
	}

	var buckets []driver.QuotaBucket
	if usage.err == nil {
		var err error
		buckets, err = parseUsageFrame(usage.raw)
		if err != nil {
			return nil, fmt.Errorf("agy: parse /usage: %w", err)
		}
	}

	quota := &driver.DriverQuota{
		DriverID:  d.cfg.ID,
		Name:      "Antigravity",
		Supported: true,
		FetchedAt: time.Now().UTC().Format(time.RFC3339),
		Buckets:   buckets,
	}
	if credits.err == nil {
		creditBucket, err := parseCreditsFrame(credits.raw)
		if err != nil {
			quota.Note = "AI Credits 暂不可用"
		} else {
			quota.Buckets = append(quota.Buckets, *creditBucket)
		}
	} else if usage.err == nil {
		// /usage is the primary signal; a failing /credits probe must never
		// hide the account's usage buckets.
		quota.Note = "AI Credits 暂不可用"
	}
	return quota, nil
}

// usageFrame mirrors `agy -p /usage --output-format json`.
type usageFrame struct {
	Command struct {
		Data struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					ID                string  `json:"id"`
					Name              string  `json:"name"`
					Description       string  `json:"description"`
					Window            string  `json:"window"`
					RemainingFraction float64 `json:"remaining_fraction"`
					ResetTime         string  `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// creditsFrame mirrors `agy -p /credits --output-format json`.
type creditsFrame struct {
	Command struct {
		Data struct {
			RemainingCredits float64 `json:"remaining_credits"`
		} `json:"data"`
	} `json:"command"`
}

// parseUsageFrame converts the /usage payload into normalized buckets.
func parseUsageFrame(raw []byte) ([]driver.QuotaBucket, error) {
	var frame usageFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		return nil, err
	}
	var buckets []driver.QuotaBucket
	for _, group := range frame.Command.Data.Groups {
		for _, bucket := range group.Buckets {
			fraction := clampFraction(bucket.RemainingFraction)
			b := driver.QuotaBucket{
				ID:                bucket.ID,
				Group:             group.Name,
				Label:             bucket.Name,
				Window:            bucket.Window,
				RemainingFraction: &fraction,
				Unit:              "%",
				Detail:            bucket.Description,
			}
			if reset := normalizeReset(bucket.ResetTime); reset != "" {
				b.ResetAt = reset
			}
			buckets = append(buckets, b)
		}
	}
	if len(buckets) == 0 {
		return nil, errors.New("no usage buckets")
	}
	return buckets, nil
}

// parseCreditsFrame converts the /credits payload into one AI-credits bucket.
func parseCreditsFrame(raw []byte) (*driver.QuotaBucket, error) {
	var frame creditsFrame
	if err := json.Unmarshal(raw, &frame); err != nil {
		return nil, err
	}
	remaining := frame.Command.Data.RemainingCredits
	return &driver.QuotaBucket{
		ID:        "ai-credits",
		Group:     "AI Credits",
		Label:     "AI Credits",
		Window:    "credits",
		Remaining: &remaining,
		Unit:      "credits",
	}, nil
}

func clampFraction(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

// normalizeReset drops the epoch zero placeholder AGY uses for limits that do
// not currently have a reset (for example the 100% Claude/GPT buckets).
func normalizeReset(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return ""
	}
	if t.Year() <= 1971 {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
