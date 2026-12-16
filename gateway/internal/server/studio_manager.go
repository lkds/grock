package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"grock/gateway/internal/permission"
)

// StudioColabSession represents a running Colab session from `colab sessions`.
type StudioColabSession struct {
	Name          string `json:"name"`
	Endpoint      string `json:"endpoint"`
	Hardware      string `json:"hardware"`
	Shape         string `json:"shape"`
	Variant       string `json:"variant"`
	StudioManaged bool   `json:"studioManaged"`
}

// StudioColabUsage summarizes Colab CU balance & rate.
type StudioColabUsage struct {
	Balance           float64 `json:"balance,omitempty"`
	RatePerHour       float64 `json:"ratePerHour,omitempty"`
	ActiveAssignments int     `json:"activeAssignments,omitempty"`
	Raw               string  `json:"raw,omitempty"`
}

// StudioGPUStatus combines Studio's managed leases with read-only external Colab sessions.
type StudioGPUStatus struct {
	ActiveLease      *StudioGPULease      `json:"activeLease"`
	ActiveLeases     []StudioGPULease     `json:"activeLeases"`
	ExternalSessions []StudioColabSession `json:"externalSessions"`
	Usage            *StudioColabUsage    `json:"usage,omitempty"`
	CheckedAt        string               `json:"checkedAt,omitempty"`
	Error            string               `json:"error,omitempty"`
}

// StudioCacheStats reports local output/upload storage consumption on the 30GB host disk.
type StudioCacheStats struct {
	OutputsBytes    int64  `json:"outputsBytes"`
	UploadsBytes    int64  `json:"uploadsBytes"`
	TotalBytes      int64  `json:"totalBytes"`
	TotalHuman      string `json:"totalHuman"`
	QuotaMB         int    `json:"quotaMb"`
	ArchivableCount int    `json:"archivableCount"`
	PrunableCount   int    `json:"prunableCount"`
}

type studioSubmitJobRequest struct {
	RecipeID       string          `json:"recipeId"`
	ChannelID      string          `json:"channelId,omitempty"`
	GPUType        string          `json:"gpuType,omitempty"`
	ConfirmPaidGPU bool            `json:"confirmPaidGpu,omitempty"`
	Params         json.RawMessage `json:"params"`
}

type studioConflictError struct {
	Payload map[string]any
}

func (e *studioConflictError) Error() string {
	if msg, ok := e.Payload["error"].(string); ok {
		return msg
	}
	return "conflict"
}

type studioBadRequestError struct {
	Msg string
}

func (e *studioBadRequestError) Error() string { return e.Msg }

type studioUnavailableError struct {
	Msg string
}

func (e *studioUnavailableError) Error() string { return e.Msg }

type studioWSFrame struct {
	Type    string `json:"type"`
	Payload any    `json:"payload,omitempty"`
	Time    int64  `json:"time"`
}

type studioWSConn struct {
	conn   *websocket.Conn
	send   chan []byte
	closed chan struct{}
	once   sync.Once
}

func newStudioWSConn(conn *websocket.Conn) *studioWSConn {
	return &studioWSConn{
		conn:   conn,
		send:   make(chan []byte, 256),
		closed: make(chan struct{}),
	}
}

func (c *studioWSConn) enqueue(data []byte) {
	select {
	case <-c.closed:
		return
	default:
	}
	select {
	case c.send <- data:
	case <-c.closed:
	default:
		c.close()
	}
}

func (c *studioWSConn) close() {
	c.once.Do(func() {
		close(c.closed)
		_ = c.conn.Close()
	})
}

func (c *studioWSConn) writePump() {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	defer c.close()
	for {
		select {
		case data := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-c.closed:
			return
		}
	}
}

var studioColabGPUTypes = []string{"T4", "L4", "G4", "A100", "H100"}

type colabGPUSlot struct {
	gpuType     string
	opMu        sync.Mutex
	jobCh       chan string
	leaseTimer  *time.Timer
	leaseEpoch  uint64
	activeJobID string
	activeSess  string
	copilotBusy bool
}

type studioManager struct {
	srv        *Server
	dataDir    string
	tempRoot   string
	store      *studioStore
	catalog    *studioCatalogCache
	bailian    *studioBailianInspector
	runnerPath string

	mu                      sync.Mutex
	gpuCache                *StudioGPUStatus
	gpuCacheAt              time.Time
	gpuSlots                map[string]*colabGPUSlot
	bgStarted               bool
	activeCancels           map[string]context.CancelFunc
	reverseTasks            map[string]*StudioReverseTask
	reverseCancels          map[string]context.CancelFunc
	enableMockKernelRestart bool

	bailianJobCh chan string
	assetJobCh   chan string
	stopOnce     sync.Once
	stopCh       chan struct{}
	bgOnce       sync.Once
	wg           sync.WaitGroup

	wsMu      sync.Mutex
	wsClients map[*studioWSConn]struct{}

	// Testability seams (nil/default in production).
	execRunner func(ctx context.Context, args []string, onLine func(string)) error
	blEnhance  func(ctx context.Context, ch StudioBailianChannel, prompt, model, recipeHint string) (string, error)
	blReverse  func(ctx context.Context, ch StudioBailianChannel, imagePath, model, style, extra, recipeHint string) (string, error)
}

func newStudioManager(srv *Server) *studioManager {
	dataDir := strings.TrimSpace(srv.cfg.DataDir)
	tempRoot := ""
	dbPath := ":memory:"
	if dataDir != "" {
		dbPath = filepath.Join(dataDir, "studio", "studio.db")
	} else {
		if td, err := os.MkdirTemp("", "grock-studio-*"); err == nil {
			tempRoot = td
			dataDir = td
		}
	}

	st, err := openStudioStore(dbPath)
	if err != nil {
		srv.log.Printf("studio store fallback to memory (%v)", err)
		st, _ = openStudioStore(":memory:")
	}

	gpuSlots := make(map[string]*colabGPUSlot, len(studioColabGPUTypes))
	for _, gt := range studioColabGPUTypes {
		gpuSlots[gt] = &colabGPUSlot{
			gpuType: gt,
			jobCh:   make(chan string, 32),
		}
	}
	m := &studioManager{
		srv:            srv,
		dataDir:        dataDir,
		tempRoot:       tempRoot,
		store:          st,
		catalog:        newStudioCatalogCache(""),
		bailian:        newStudioBailianInspector("", ""),
		runnerPath:     resolveStudioRunnerPath(),
		gpuSlots:       gpuSlots,
		activeCancels:  make(map[string]context.CancelFunc),
		reverseTasks:   make(map[string]*StudioReverseTask),
		reverseCancels: make(map[string]context.CancelFunc),
		bailianJobCh:   make(chan string, 32),
		assetJobCh:     make(chan string, 64),
		stopCh:         make(chan struct{}),
		wsClients:      make(map[*studioWSConn]struct{}),
	}
	if srv.cfg.DataDir == "" {
		// Keep unit tests hermetic unless explicitly configured.
		m.bailian.skipQuota = true
	}
	_ = ensureSeededStudioRecipes(m.dataDir)
	return m
}

func resolveStudioRunnerPath() string {
	if p := strings.TrimSpace(os.Getenv("GROCK_STUDIO_RUNNER")); p != "" {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "..", "scripts", "studio_runner.py")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if wd, err := os.Getwd(); err == nil {
		for _, rel := range []string{
			filepath.Join(wd, "scripts", "studio_runner.py"),
			filepath.Join(wd, "..", "scripts", "studio_runner.py"),
		} {
			if _, err := os.Stat(rel); err == nil {
				return rel
			}
		}
	}
	return "/root/grock/scripts/studio_runner.py"
}

func newStudioID(prefix string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func gpuTypeFromLeaseOrSession(gpuType, sessionName string) string {
	gt := strings.ToUpper(strings.TrimSpace(gpuType))
	if gt != "" {
		return gt
	}
	if strings.HasPrefix(sessionName, "studio-") {
		rest := strings.TrimPrefix(sessionName, "studio-")
		if idx := strings.IndexByte(rest, '-'); idx > 0 {
			cand := strings.ToUpper(rest[:idx])
			if slices.Contains(studioColabGPUTypes, cand) {
				return cand
			}
		}
	}
	return "L4"
}

func (m *studioManager) slotForGPULocked(gpuType string) *colabGPUSlot {
	gt := strings.ToUpper(strings.TrimSpace(gpuType))
	if gt == "" {
		gt = "L4"
	}
	if m.gpuSlots == nil {
		m.gpuSlots = make(map[string]*colabGPUSlot)
	}
	slot, ok := m.gpuSlots[gt]
	if !ok {
		slot = &colabGPUSlot{
			gpuType: gt,
			jobCh:   make(chan string, 32),
		}
		m.gpuSlots[gt] = slot
		if m.bgStarted {
			select {
			case <-m.stopCh:
			default:
				m.wg.Add(1)
				go m.workerLoop(slot.jobCh)
			}
		}
	}
	return slot
}

func (m *studioManager) slotForGPU(gpuType string) *colabGPUSlot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.slotForGPULocked(gpuType)
}

func (m *studioManager) restartKernelBestEffort(sessionName string) {
	name := strings.TrimSpace(sessionName)
	if !strings.HasPrefix(name, "studio-") {
		return
	}
	if m.execRunner != nil && !m.enableMockKernelRestart {
		return
	}
	select {
	case <-m.stopCh:
		return
	default:
	}
	cCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-m.stopCh:
			cancel()
		case <-stopWatch:
		}
	}()
	defer close(stopWatch)
	_ = m.runnerCmd(cCtx, []string{"gpu-restart-kernel", "--session", name}, nil)
}

func (m *studioManager) StartBackground() {
	if m == nil {
		return
	}
	m.bgOnce.Do(func() {
		if m.store != nil {
			if n, err := m.store.MarkInterruptedJobsFailed(context.Background()); err == nil && n > 0 {
				m.srv.log.Printf("studio: marked %d interrupted job(s) failed after restart", n)
			}
		}
		m.mu.Lock()
		m.bgStarted = true
		slotChannels := make([]<-chan string, 0, len(m.gpuSlots))
		for _, slot := range m.gpuSlots {
			slotChannels = append(slotChannels, slot.jobCh)
		}
		m.mu.Unlock()

		m.wg.Add(4 + len(slotChannels))
		go m.workerLoop(m.bailianJobCh)
		go m.workerLoop(m.bailianJobCh)
		for _, ch := range slotChannels {
			go m.workerLoop(ch)
		}
		go m.assetWorkerLoop()
		go m.assetWorkerLoop()

		if m.srv.cfg.DataDir != "" {
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				m.reconcileActiveLeaseOnStartup()
			}()
		}
	})
}

func (m *studioManager) Close() {
	if m == nil {
		return
	}
	m.stopOnce.Do(func() {
		close(m.stopCh)
		m.mu.Lock()
		for _, slot := range m.gpuSlots {
			slot.leaseEpoch++
			if slot.leaseTimer != nil {
				slot.leaseTimer.Stop()
				slot.leaseTimer = nil
			}
		}
		cancels := make([]context.CancelFunc, 0, len(m.activeCancels)+len(m.reverseCancels))
		for _, c := range m.activeCancels {
			if c != nil {
				cancels = append(cancels, c)
			}
		}
		for _, c := range m.reverseCancels {
			if c != nil {
				cancels = append(cancels, c)
			}
		}
		m.mu.Unlock()
		for _, c := range cancels {
			c()
		}
		m.closeAllWS()
		m.wg.Wait()
		if m.store != nil {
			_ = m.store.Close()
		}
		if m.tempRoot != "" {
			_ = os.RemoveAll(m.tempRoot)
		}
	})
}

func (m *studioManager) studioSubdir(sub ...string) string {
	parts := append([]string{m.dataDir, "studio"}, sub...)
	return filepath.Join(parts...)
}

func (m *studioManager) runnerCmd(ctx context.Context, args []string, onLine func(string)) error {
	if m.execRunner != nil {
		return m.execRunner(ctx, args, onLine)
	}
	fullArgs := append([]string{m.runnerPath}, args...)
	cmd := exec.CommandContext(ctx, "python3", fullArgs...)
	cmd.Env = stripProxyFromEnv(os.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start studio_runner.py: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && onLine != nil {
			onLine(line)
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if waitErr != nil {
		errText := strings.TrimSpace(stderrBuf.String())
		if errText != "" {
			return fmt.Errorf("%w: %s", waitErr, errText)
		}
		return waitErr
	}
	return scanErr
}

func stripProxyFromEnv(base []string) []string {
	out := make([]string, 0, len(base))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		// Only unset ALL_PROXY/all_proxy (socks5h breaks Python requests);
		// keep HTTP_PROXY/HTTPS_PROXY so split-routing proxy reaches Colab.
		if strings.EqualFold(k, "ALL_PROXY") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func (m *studioManager) reconcileActiveLeaseOnStartup() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	leases, err := m.store.ListActiveLeases(ctx)
	if err != nil || len(leases) == 0 {
		return
	}
	liveSessions := make(map[string]bool)
	status, sErr := m.fetchGPUStatusLive(ctx)
	if sErr == nil {
		for _, s := range status.ExternalSessions {
			liveSessions[s.Name] = true
		}
	}
	var runnerRes struct {
		Sessions []StudioColabSession `json:"sessions"`
		OK       bool                 `json:"ok"`
	}
	var rawLines []string
	if rErr := m.runnerCmd(ctx, []string{"gpu-sessions"}, func(line string) {
		rawLines = append(rawLines, line)
	}); rErr != nil {
		return
	}
	if len(rawLines) > 0 && json.Unmarshal([]byte(rawLines[len(rawLines)-1]), &runnerRes) == nil {
		for _, s := range runnerRes.Sessions {
			liveSessions[s.Name] = true
		}
	} else if sErr != nil {
		return
	}

	for i := range leases {
		lease := leases[i]
		if !strings.HasPrefix(lease.SessionName, "studio-") {
			continue
		}
		if !liveSessions[lease.SessionName] {
			lease.Status = leaseStatusStopped
			lease.StoppedAt = studioNowISO()
			lease.ExpiresAt = ""
			_ = m.store.UpsertLease(ctx, lease)
			continue
		}
		remaining := 10 * time.Minute
		if lease.ExpiresAt != "" {
			if exp, perr := time.Parse(time.RFC3339Nano, lease.ExpiresAt); perr == nil {
				remaining = time.Until(exp)
			}
		}
		if remaining <= 0 {
			_ = m.stopStudioSession(context.Background(), lease.SessionName, "开机前已过期的留卡租约自动释放")
			continue
		}
		lease.Status = leaseStatusReady
		_ = m.store.UpsertLease(ctx, lease)
		m.armLeaseTimer(lease.GPUType, lease.SessionName, remaining)
	}
}

func (m *studioManager) pauseLeaseTimer(gpuType string) {
	gt := strings.ToUpper(strings.TrimSpace(gpuType))
	if gt == "" {
		return
	}
	m.mu.Lock()
	slot := m.slotForGPULocked(gt)
	slot.leaseEpoch++
	if slot.leaseTimer != nil {
		slot.leaseTimer.Stop()
		slot.leaseTimer = nil
	}
	m.mu.Unlock()
}

func (m *studioManager) armLeaseTimer(gpuType, sessionName string, ttl time.Duration) {
	if !strings.HasPrefix(sessionName, "studio-") {
		return
	}
	gt := gpuTypeFromLeaseOrSession(gpuType, sessionName)
	if ttl < time.Second {
		ttl = time.Second
	}
	m.mu.Lock()
	slot := m.slotForGPULocked(gt)
	slot.leaseEpoch++
	epoch := slot.leaseEpoch
	if slot.leaseTimer != nil {
		slot.leaseTimer.Stop()
	}
	slot.leaseTimer = time.AfterFunc(ttl, func() {
		select {
		case <-m.stopCh:
			return
		default:
		}
		m.mu.Lock()
		curSlot := m.slotForGPULocked(gt)
		if curSlot.leaseEpoch != epoch || curSlot.activeJobID != "" || curSlot.copilotBusy {
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		_ = m.stopStudioSession(context.Background(), sessionName, "10 分钟无返工自动释放")
	})
	m.mu.Unlock()
}

func (m *studioManager) stopStudioSession(ctx context.Context, sessionName, reason string) error {
	name := strings.TrimSpace(sessionName)
	if name == "" || !strings.HasPrefix(name, "studio-") {
		return &studioBadRequestError{Msg: fmt.Sprintf("仅允许释放 Studio 托管会话 (studio-*)，拒绝操作 %q", name)}
	}
	lease, _ := m.store.GetLeaseBySession(ctx, name)
	gt := ""
	if lease != nil {
		gt = lease.GPUType
	}
	m.pauseLeaseTimer(gpuTypeFromLeaseOrSession(gt, name))
	if lease != nil && lease.SessionName == name {
		lease.Status = leaseStatusStopping
		_ = m.store.UpsertLease(ctx, *lease)
		m.broadcastGPUState(ctx)
	}

	cCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	var lines []string
	err := m.runnerCmd(cCtx, []string{"gpu-stop", "--session", name}, func(line string) {
		lines = append(lines, line)
	})
	now := studioNowISO()
	if lease != nil && lease.SessionName == name {
		if err != nil {
			lease.Status = leaseStatusError
			lease.Error = err.Error()
		} else {
			lease.Status = leaseStatusStopped
			lease.StoppedAt = now
			lease.ExpiresAt = ""
			lease.Error = reason
		}
		_ = m.store.UpsertLease(ctx, *lease)
	}
	m.invalidateGPUCache()
	m.broadcastGPUState(ctx)
	return err
}

func (m *studioManager) invalidateGPUCache() {
	m.mu.Lock()
	m.gpuCache = nil
	m.gpuCacheAt = time.Time{}
	m.mu.Unlock()
}

func (m *studioManager) buildGPUStatusSnapshot(ctx context.Context) StudioGPUStatus {
	leases, _ := m.store.ListActiveLeases(ctx)
	if leases == nil {
		leases = []StudioGPULease{}
	}
	var primary *StudioGPULease
	if len(leases) > 0 {
		cp := leases[0]
		primary = &cp
	}
	out := StudioGPUStatus{
		ActiveLease:      primary,
		ActiveLeases:     leases,
		ExternalSessions: []StudioColabSession{},
		CheckedAt:        studioNowISO(),
	}
	m.mu.Lock()
	if m.gpuCache != nil {
		if len(m.gpuCache.ExternalSessions) > 0 {
			out.ExternalSessions = append([]StudioColabSession(nil), m.gpuCache.ExternalSessions...)
		}
		out.Usage = m.gpuCache.Usage
		if m.gpuCache.CheckedAt != "" {
			out.CheckedAt = m.gpuCache.CheckedAt
		}
		out.Error = m.gpuCache.Error
	}
	m.mu.Unlock()
	return out
}

func (m *studioManager) GetGPUStatus(ctx context.Context, forceRefresh bool) StudioGPUStatus {
	m.mu.Lock()
	if !forceRefresh && m.gpuCache != nil && time.Since(m.gpuCacheAt) < 20*time.Second {
		cp := *m.gpuCache
		if m.gpuCache.ActiveLeases != nil {
			cp.ActiveLeases = append([]StudioGPULease(nil), m.gpuCache.ActiveLeases...)
		} else {
			cp.ActiveLeases = []StudioGPULease{}
		}
		if len(m.gpuCache.ExternalSessions) > 0 {
			cp.ExternalSessions = append([]StudioColabSession(nil), m.gpuCache.ExternalSessions...)
		} else {
			cp.ExternalSessions = []StudioColabSession{}
		}
		m.mu.Unlock()
		return cp
	}
	m.mu.Unlock()

	status, err := m.fetchGPUStatusLive(ctx)
	if err == nil {
		m.mu.Lock()
		cached := status
		if status.ActiveLeases != nil {
			cached.ActiveLeases = append([]StudioGPULease(nil), status.ActiveLeases...)
		}
		if len(status.ExternalSessions) > 0 {
			cached.ExternalSessions = append([]StudioColabSession(nil), status.ExternalSessions...)
		}
		m.gpuCache = &cached
		m.gpuCacheAt = time.Now()
		m.mu.Unlock()
	}
	return status
}

func (m *studioManager) fetchGPUStatusLive(ctx context.Context) (StudioGPUStatus, error) {
	leases, _ := m.store.ListActiveLeases(ctx)
	if leases == nil {
		leases = []StudioGPULease{}
	}
	var primary *StudioGPULease
	if len(leases) > 0 {
		cp := leases[0]
		primary = &cp
	}
	out := StudioGPUStatus{
		ActiveLease:      primary,
		ActiveLeases:     leases,
		ExternalSessions: []StudioColabSession{},
		CheckedAt:        studioNowISO(),
	}

	qCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var lastLine string
	err := m.runnerCmd(qCtx, []string{"gpu-sessions"}, func(line string) {
		lastLine = line
	})
	if err != nil {
		out.Error = err.Error()
		return out, err
	}
	var parsed struct {
		Sessions []StudioColabSession `json:"sessions"`
		Usage    *StudioColabUsage    `json:"usage"`
		OK       bool                 `json:"ok"`
		Error    string               `json:"error"`
	}
	if lastLine != "" {
		if jerr := json.Unmarshal([]byte(lastLine), &parsed); jerr == nil {
			out.Usage = parsed.Usage
			if !parsed.OK && parsed.Error != "" {
				out.Error = parsed.Error
			}
			managedByName := make(map[string]StudioColabSession)
			var managedOrder []string
			for i := range parsed.Sessions {
				s := parsed.Sessions[i]
				if s.StudioManaged {
					managedByName[s.Name] = s
					managedOrder = append(managedOrder, s.Name)
				} else {
					out.ExternalSessions = append(out.ExternalSessions, s)
				}
			}

			finalLeases := make([]StudioGPULease, 0, len(leases)+len(managedOrder))
			seen := make(map[string]bool, len(leases)+len(managedOrder))
			for _, l := range leases {
				if _, ok := managedByName[l.SessionName]; ok {
					finalLeases = append(finalLeases, l)
					seen[l.SessionName] = true
				} else if parsed.OK && l.Status == leaseStatusReady {
					// Reconcile stale ready lease that disappeared externally.
					l.Status = leaseStatusStopped
					l.StoppedAt = studioNowISO()
					l.ExpiresAt = ""
					_ = m.store.UpsertLease(ctx, l)
				} else {
					finalLeases = append(finalLeases, l)
					seen[l.SessionName] = true
				}
			}
			for _, name := range managedOrder {
				if seen[name] {
					continue
				}
				s := managedByName[name]
				hw := strings.ToUpper(strings.TrimSpace(s.Hardware))
				if hw == "" {
					hw = gpuTypeFromLeaseOrSession("", s.Name)
				}
				newLease := StudioGPULease{
					ID:           newStudioID("lease"),
					SessionName:  s.Name,
					GPUType:      hw,
					Status:       leaseStatusReady,
					LoadedFamily: "",
					LoadedModels: []string{},
					StartedAt:    studioNowISO(),
					LastActiveAt: studioNowISO(),
					ExpiresAt:    time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339Nano),
				}
				_ = m.store.UpsertLease(ctx, newLease)
				finalLeases = append(finalLeases, newLease)
				m.armLeaseTimer(newLease.GPUType, newLease.SessionName, 10*time.Minute)
			}
			out.ActiveLeases = finalLeases
			if len(finalLeases) > 0 {
				cp := finalLeases[0]
				out.ActiveLease = &cp
			} else {
				out.ActiveLease = nil
			}
		}
	}
	return out, nil
}

func (m *studioManager) resolveTargetLease(ctx context.Context, sessionName string) (*StudioGPULease, error) {
	name := strings.TrimSpace(sessionName)
	if name == "" {
		return m.store.GetActiveLease(ctx)
	}
	lease, err := m.store.GetLeaseBySession(ctx, name)
	if err != nil {
		return nil, err
	}
	if lease == nil || lease.Status == leaseStatusStopped {
		return nil, &studioBadRequestError{Msg: fmt.Sprintf("未找到活跃的 Studio 会话 %q", name)}
	}
	return lease, nil
}

func (m *studioManager) ExtendLease(ctx context.Context, sessionName string) (StudioGPUStatus, error) {
	lease, err := m.resolveTargetLease(ctx, sessionName)
	if err != nil {
		return StudioGPUStatus{}, err
	}
	if lease == nil || !strings.HasPrefix(lease.SessionName, "studio-") {
		return StudioGPUStatus{}, &studioBadRequestError{Msg: "当前没有可续期的 Studio 热卡"}
	}
	settings, _ := m.store.LoadSettings(ctx)
	ttl := time.Duration(settings.LeaseTTLSec) * time.Second
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	lease.LastActiveAt = studioNowISO()
	lease.ExpiresAt = time.Now().UTC().Add(ttl).Format(time.RFC3339Nano)
	if lease.Status != leaseStatusBusy {
		lease.Status = leaseStatusReady
	}
	if err := m.store.UpsertLease(ctx, *lease); err != nil {
		return StudioGPUStatus{}, err
	}
	if lease.Status != leaseStatusBusy {
		m.armLeaseTimer(lease.GPUType, lease.SessionName, ttl)
	}
	m.invalidateGPUCache()
	m.broadcastGPUState(ctx)
	snap := m.buildGPUStatusSnapshot(ctx)
	snap.ActiveLease = lease
	return snap, nil
}

func (m *studioManager) FreeLeaseVRAM(ctx context.Context, sessionName string) error {
	lease, err := m.resolveTargetLease(ctx, sessionName)
	if err != nil {
		return err
	}
	if lease == nil || !strings.HasPrefix(lease.SessionName, "studio-") {
		return &studioBadRequestError{Msg: "当前没有运行中的 Studio GPU 会话"}
	}
	cCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	if err := m.runnerCmd(cCtx, []string{"gpu-free", "--session", lease.SessionName}, nil); err != nil {
		return err
	}
	lease.LoadedFamily = ""
	lease.LoadedModels = []string{}
	lease.LastActiveAt = studioNowISO()
	_ = m.store.UpsertLease(ctx, *lease)
	m.invalidateGPUCache()
	m.broadcastGPUState(ctx)
	return nil
}

func (m *studioManager) StopActiveLease(ctx context.Context, sessionName string) error {
	lease, err := m.resolveTargetLease(ctx, sessionName)
	if err != nil {
		return err
	}
	if lease == nil {
		return &studioBadRequestError{Msg: "当前没有活跃的 Studio GPU 会话"}
	}
	return m.stopStudioSession(ctx, lease.SessionName, "用户手动释卡")
}

func (m *studioManager) SubmitJob(ctx context.Context, req studioSubmitJobRequest) (StudioJob, error) {
	m.StartBackground()
	recipe, err := findStudioRecipe(m.dataDir, strings.TrimSpace(req.RecipeID))
	if err != nil {
		return StudioJob{}, err
	}
	paramsMap := map[string]any{}
	if len(bytes.TrimSpace(req.Params)) > 0 {
		if err := json.Unmarshal(req.Params, &paramsMap); err != nil {
			return StudioJob{}, &studioBadRequestError{Msg: "params JSON 无效: " + err.Error()}
		}
	}

	// Validate required recipe inputs generically
	for _, inp := range recipe.Inputs {
		if !inp.Required {
			continue
		}
		v, ok := paramsMap[inp.Key]
		if !ok || v == nil {
			return StudioJob{}, &studioBadRequestError{Msg: fmt.Sprintf("请填写「%s」", inp.Label)}
		}
		switch inp.Type {
		case "textarea", "text":
			if strings.TrimSpace(fmt.Sprint(v)) == "" {
				return StudioJob{}, &studioBadRequestError{Msg: fmt.Sprintf("「%s」不能为空", inp.Label)}
			}
		case "image_list":
			arr, ok := v.([]any)
			if !ok || len(arr) == 0 {
				return StudioJob{}, &studioBadRequestError{Msg: fmt.Sprintf("请至少选择 1 张「%s」", inp.Label)}
			}
		}
	}

	settings, _ := m.store.LoadSettings(ctx)
	jobID := newStudioID("sjob")
	channelID := ""
	var selectedChannel StudioBailianChannel
	gpuType := ""

	switch recipe.Engine {
	case engineBailianBL:
		blStatus := m.bailian.Inspect(ctx, settings.DefaultBailianChannel)
		ch, ok := ResolveStudioBailianChannel(blStatus.Channels, req.ChannelID, settings.DefaultBailianChannel)
		if !ok {
			return StudioJob{}, &studioUnavailableError{Msg: "未找到可用的百炼通道，请检查 ~/.bailian/config.json"}
		}
		if !ch.Online {
			return StudioJob{}, &studioUnavailableError{Msg: fmt.Sprintf("百炼通道「%s」当前不可用: %s", ch.Label, ch.HealthDetail)}
		}
		if okCap, msg := CheckChannelCapability(ch, recipe.Capability); !okCap {
			return StudioJob{}, &studioConflictError{Payload: map[string]any{
				"error":                 msg,
				"requiresChannelSwitch": true,
				"suggestedChannel":      "default",
				"capability":            recipe.Capability,
			}}
		}
		selectedChannel = ch
		channelID = ch.ID

	case engineColabComfy:
		gpuType = strings.ToUpper(strings.TrimSpace(req.GPUType))
		if gpuType == "" {
			gpuType = strings.ToUpper(strings.TrimSpace(settings.DefaultGPU))
		}
		if gpuType == "" {
			gpuType = "L4"
		}
		if !slices.Contains([]string{"T4", "L4", "G4", "A100", "H100"}, gpuType) {
			return StudioJob{}, &studioBadRequestError{Msg: "不支持的 Colab GPU 类型: " + gpuType}
		}
		if (gpuType == "A100" || gpuType == "H100") && !req.ConfirmPaidGPU {
			return StudioJob{}, &studioConflictError{Payload: map[string]any{
				"error":           fmt.Sprintf("选择 %s 高算力卡消耗 CU 较高，请确认后继续", gpuType),
				"requiresConfirm": true,
				"gpuType":         gpuType,
			}}
		}
	default:
		return StudioJob{}, &studioBadRequestError{Msg: "未知配方引擎: " + recipe.Engine}
	}

	jobDir := m.studioSubdir("jobs", jobID)
	outDir := m.studioSubdir("outputs", jobID)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		return StudioJob{}, err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return StudioJob{}, err
	}
	specPath := filepath.Join(jobDir, "spec.json")
	logPath := filepath.Join(jobDir, "runner.log")

	var prevLease *StudioGPULease
	if recipe.Engine == engineColabComfy {
		prevLease, _ = m.store.GetActiveLeaseByGPU(ctx, gpuType)
	}
	preferredSession := ""
	prevFamily := ""
	if prevLease != nil && strings.HasPrefix(prevLease.SessionName, "studio-") && strings.EqualFold(prevLease.GPUType, gpuType) {
		preferredSession = prevLease.SessionName
		prevFamily = prevLease.LoadedFamily
	}

	spec := map[string]any{
		"job_id":        jobID,
		"engine":        recipe.Engine,
		"recipe":        recipe,
		"params":        paramsMap,
		"out_dir":       outDir,
		"log_path":      logPath,
		"prefix":        jobID,
		"bl_bin":        m.bailian.blPath,
		"asset_hub_dir": m.catalog.HubDir(),
		"gpu_type":      gpuType,
		"session_name":  preferredSession,
		"prev_family":   prevFamily,
	}
	if recipe.Engine == engineBailianBL {
		spec["channel"] = selectedChannel
	}
	specRaw, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return StudioJob{}, err
	}
	if err := os.WriteFile(specPath, specRaw, 0o600); err != nil {
		return StudioJob{}, err
	}

	paramsRaw, _ := json.Marshal(paramsMap)
	metaRaw, _ := json.Marshal(map[string]any{
		"specPath": specPath,
		"gpuType":  gpuType,
	})
	job := StudioJob{
		ID:           jobID,
		Engine:       recipe.Engine,
		RecipeID:     recipe.ID,
		RecipeName:   recipe.Name,
		ChannelID:    channelID,
		Family:       recipe.Family,
		Status:       jobStatusQueued,
		StageLabel:   "排队准备中…",
		ProgressPct:  5,
		Params:       paramsRaw,
		ResolvedMeta: metaRaw,
		LogPath:      logPath,
		CreatedAt:    studioNowISO(),
	}
	if err := m.store.CreateJob(ctx, job); err != nil {
		return StudioJob{}, err
	}
	m.broadcast("job_update", job)

	targetCh := m.bailianJobCh
	if recipe.Engine == engineColabComfy {
		targetCh = m.slotForGPU(gpuType).jobCh
	}
	select {
	case targetCh <- jobID:
	default:
		_, _ = m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
			j.Status = jobStatusFailed
			j.Error = "任务队列已满，请稍后再试"
			j.FinishedAt = studioNowISO()
			return nil
		})
		return StudioJob{}, &studioUnavailableError{Msg: "任务队列已满"}
	}
	return job, nil
}

func (m *studioManager) CancelJob(ctx context.Context, id string) (StudioJob, error) {
	job, err := m.store.GetJob(ctx, id)
	if err != nil {
		return StudioJob{}, err
	}
	switch job.Status {
	case jobStatusDone, jobStatusFailed, jobStatusCancelled:
		return job, nil
	}

	m.mu.Lock()
	cancel := m.activeCancels[id]
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	updated, err := m.store.UpdateJob(ctx, id, func(j *StudioJob) error {
		if j.Status == jobStatusDone || j.Status == jobStatusFailed {
			return nil
		}
		j.Status = jobStatusCancelled
		j.StageLabel = "已取消"
		j.FinishedAt = studioNowISO()
		return nil
	})
	if err != nil {
		return StudioJob{}, err
	}
	m.broadcast("job_update", updated)
	return updated, nil
}

func (m *studioManager) workerLoop(ch <-chan string) {
	defer m.wg.Done()
	for {
		select {
		case <-m.stopCh:
			return
		case jobID := <-ch:
			m.executeJob(jobID)
		}
	}
}

func (m *studioManager) refreshColabSpecLease(ctx context.Context, specPath string) (string, string) {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return "", ""
	}
	var spec map[string]any
	if json.Unmarshal(raw, &spec) != nil {
		return "", ""
	}
	gpuType, _ := spec["gpu_type"].(string)
	gpuType = strings.ToUpper(strings.TrimSpace(gpuType))
	prevLease, _ := m.store.GetActiveLeaseByGPU(ctx, gpuType)
	preferredSession := ""
	prevFamily := ""
	if prevLease != nil && strings.HasPrefix(prevLease.SessionName, "studio-") && strings.EqualFold(prevLease.GPUType, gpuType) {
		preferredSession = prevLease.SessionName
		prevFamily = prevLease.LoadedFamily
	}
	spec["session_name"] = preferredSession
	spec["prev_family"] = prevFamily
	if updatedRaw, err := json.MarshalIndent(spec, "", "  "); err == nil {
		_ = os.WriteFile(specPath, updatedRaw, 0o600)
	}
	return gpuType, preferredSession
}

func (m *studioManager) executeJob(jobID string) {
	ctx := context.Background()
	job, err := m.store.GetJob(ctx, jobID)
	if err != nil || job.Status == jobStatusCancelled {
		return
	}

	var metaObj struct {
		SpecPath string `json:"specPath"`
		GPUType  string `json:"gpuType"`
	}
	_ = json.Unmarshal(job.ResolvedMeta, &metaObj)
	specPath := metaObj.SpecPath
	if specPath == "" {
		specPath = m.studioSubdir("jobs", jobID, "spec.json")
	}
	gpuType := strings.ToUpper(strings.TrimSpace(metaObj.GPUType))
	if gpuType == "" {
		gpuType = "L4"
	}

	if job.Engine == engineColabComfy {
		slot := m.slotForGPU(gpuType)
		slot.opMu.Lock()
		defer slot.opMu.Unlock()
		if cur, gerr := m.store.GetJob(ctx, jobID); gerr == nil && cur.Status == jobStatusCancelled {
			return
		}
		m.pauseLeaseTimer(gpuType)
	}

	jobCtx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.activeCancels[jobID] = cancel
	if job.Engine == engineColabComfy {
		slot := m.slotForGPULocked(gpuType)
		slot.activeJobID = jobID
		slot.activeSess = ""
	}
	m.mu.Unlock()

	defer func() {
		cancel()
		m.mu.Lock()
		delete(m.activeCancels, jobID)
		if job.Engine == engineColabComfy {
			slot := m.slotForGPULocked(gpuType)
			if slot.activeJobID == jobID {
				slot.activeJobID = ""
				slot.activeSess = ""
			}
		}
		m.mu.Unlock()
	}()

	var lastLeaseSession string
	if job.Engine == engineColabComfy {
		if _, prefSess := m.refreshColabSpecLease(ctx, specPath); prefSess != "" {
			lastLeaseSession = prefSess
			m.mu.Lock()
			m.slotForGPULocked(gpuType).activeSess = prefSess
			m.mu.Unlock()
		}
	}

	startedJob, _ := m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
		if j.Status == jobStatusCancelled {
			return nil
		}
		j.Status = jobStatusRunning
		j.StageLabel = "启动执行器…"
		j.ProgressPct = 10
		j.StartedAt = studioNowISO()
		return nil
	})
	m.broadcast("job_update", startedJob)

	var lastErrMsg string
	var createdOutputIDs []string

	runErr := m.runnerCmd(jobCtx, []string{"run", "--spec", specPath}, func(line string) {
		var ev struct {
			Event        string          `json:"event"`
			Status       string          `json:"status"`
			Label        string          `json:"label"`
			Pct          int             `json:"pct"`
			Step         int             `json:"step"`
			Total        int             `json:"total"`
			Code         string          `json:"code"`
			Message      string          `json:"message"`
			SessionName  string          `json:"session_name"`
			GPUType      string          `json:"gpu_type"`
			LoadedFamily string          `json:"loaded_family"`
			LoadedModels []string        `json:"loaded_models"`
			Seq          int             `json:"seq"`
			Kind         string          `json:"kind"`
			LocalPath    string          `json:"local_path"`
			Filename     string          `json:"filename"`
			Width        int             `json:"width"`
			Height       int             `json:"height"`
			SizeBytes    int64           `json:"size_bytes"`
			ElapsedSec   float64         `json:"elapsed_sec"`
			Seed         int64           `json:"seed"`
			Meta         json.RawMessage `json:"meta"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			return
		}
		switch ev.Event {
		case "stage":
			u, uerr := m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
				if j.Status == jobStatusCancelled {
					return nil
				}
				if ev.Status != "" {
					j.Status = ev.Status
				}
				if ev.Label != "" {
					j.StageLabel = ev.Label
				}
				if ev.Pct > 0 {
					j.ProgressPct = ev.Pct
				}
				return nil
			})
			if uerr == nil {
				m.broadcast("job_update", u)
			}
		case "progress":
			u, uerr := m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
				j.StepCurrent = ev.Step
				j.StepTotal = ev.Total
				if ev.Label != "" {
					j.StageLabel = ev.Label
				}
				return nil
			})
			if uerr == nil {
				m.broadcast("job_update", u)
			}
		case "warning":
			u, uerr := m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
				if ev.Message != "" {
					j.Warnings = append(j.Warnings, ev.Message)
				}
				return nil
			})
			if uerr == nil {
				m.broadcast("job_update", u)
			}
		case "lease_update":
			if ev.SessionName != "" {
				lastLeaseSession = ev.SessionName
				leaseGPU := gpuTypeFromLeaseOrSession(ev.GPUType, ev.SessionName)
				if strings.TrimSpace(ev.GPUType) == "" && gpuType != "" {
					leaseGPU = gpuType
				}
				m.mu.Lock()
				m.slotForGPULocked(gpuType).activeSess = ev.SessionName
				m.mu.Unlock()

				existing, _ := m.store.GetLeaseBySession(ctx, ev.SessionName)
				lid := newStudioID("lease")
				started := studioNowISO()
				if existing != nil {
					lid = existing.ID
					if existing.StartedAt != "" {
						started = existing.StartedAt
					}
				} else if sameGPU, _ := m.store.GetActiveLeaseByGPU(ctx, leaseGPU); sameGPU != nil && sameGPU.SessionName != ev.SessionName && strings.HasPrefix(sameGPU.SessionName, "studio-") {
					sameGPU.Status = leaseStatusStopped
					sameGPU.StoppedAt = studioNowISO()
					sameGPU.ExpiresAt = ""
					_ = m.store.UpsertLease(ctx, *sameGPU)
				}
				lease := StudioGPULease{
					ID:           lid,
					SessionName:  ev.SessionName,
					GPUType:      leaseGPU,
					Status:       ev.Status,
					LoadedFamily: ev.LoadedFamily,
					LoadedModels: ev.LoadedModels,
					StartedAt:    started,
					LastActiveAt: studioNowISO(),
				}
				_ = m.store.UpsertLease(ctx, lease)
				_, _ = m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
					j.LeaseID = lid
					return nil
				})
				m.invalidateGPUCache()
				m.broadcastGPUState(ctx)
			}
		case "output_ready":
			outID := newStudioID("sout")
			outRec := StudioOutput{
				ID:          outID,
				JobID:       jobID,
				Seq:         ev.Seq,
				Kind:        ev.Kind,
				LocalPath:   ev.LocalPath,
				Filename:    ev.Filename,
				Width:       ev.Width,
				Height:      ev.Height,
				SizeBytes:   ev.SizeBytes,
				ElapsedSec:  ev.ElapsedSec,
				Seed:        ev.Seed,
				Meta:        ev.Meta,
				QuarkStatus: quarkStatusNone,
				CreatedAt:   studioNowISO(),
			}
			if ierr := m.store.InsertOutput(ctx, outRec); ierr == nil {
				createdOutputIDs = append(createdOutputIDs, outID)
				m.broadcast("output_ready", outRec)
			}
		case "error":
			lastErrMsg = ev.Message
		}
	})

	curJob, _ := m.store.GetJob(ctx, jobID)
	settings, _ := m.store.LoadSettings(ctx)

	// Re-arm 10-minute Colab lease countdown after Colab work finishes (unless another Colab job is already waiting on the same GPU slot).
	if job.Engine == engineColabComfy {
		if (curJob.Status == jobStatusCancelled || jobCtx.Err() == context.Canceled) && lastLeaseSession != "" && strings.HasPrefix(lastLeaseSession, "studio-") {
			m.restartKernelBestEffort(lastLeaseSession)
		}
		hasMoreColab := len(m.slotForGPU(gpuType).jobCh) > 0
		var lease *StudioGPULease
		if lastLeaseSession != "" {
			lease, _ = m.store.GetLeaseBySession(ctx, lastLeaseSession)
		}
		if lease == nil {
			lease, _ = m.store.GetActiveLeaseByGPU(ctx, gpuType)
		}
		if lease != nil && lease.Status != leaseStatusStopped && strings.HasPrefix(lease.SessionName, "studio-") {
			ttl := time.Duration(settings.LeaseTTLSec) * time.Second
			if ttl <= 0 {
				ttl = 10 * time.Minute
			}
			lease.Status = leaseStatusReady
			lease.LastActiveAt = studioNowISO()
			if !hasMoreColab {
				lease.ExpiresAt = time.Now().UTC().Add(ttl).Format(time.RFC3339Nano)
			} else {
				lease.ExpiresAt = ""
			}
			_ = m.store.UpsertLease(ctx, *lease)
			if !hasMoreColab {
				m.armLeaseTimer(lease.GPUType, lease.SessionName, ttl)
			}
			m.invalidateGPUCache()
			m.broadcastGPUState(ctx)
		} else if !hasMoreColab && lastLeaseSession != "" && strings.HasPrefix(lastLeaseSession, "studio-") {
			m.armLeaseTimer(gpuType, lastLeaseSession, 10*time.Minute)
		}
	}

	if curJob.Status == jobStatusCancelled || jobCtx.Err() == context.Canceled {
		finalJob, _ := m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
			j.Status = jobStatusCancelled
			j.StageLabel = "已取消"
			if j.FinishedAt == "" {
				j.FinishedAt = studioNowISO()
			}
			return nil
		})
		m.broadcast("job_update", finalJob)
		return
	}

	if runErr != nil || lastErrMsg != "" {
		msg := lastErrMsg
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		finalJob, _ := m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
			j.Status = jobStatusFailed
			j.StageLabel = "生成失败"
			j.Error = msg
			j.FinishedAt = studioNowISO()
			return nil
		})
		m.broadcast("job_update", finalJob)
		m.notifyIfIdle("AI 创作失败", fmt.Sprintf("%s：%s", finalJob.RecipeName, msg))
		return
	}

	finalJob, _ := m.store.UpdateJob(ctx, jobID, func(j *StudioJob) error {
		j.Status = jobStatusDone
		j.StageLabel = fmt.Sprintf("已完成 (%d 张)", len(createdOutputIDs))
		j.ProgressPct = 100
		j.FinishedAt = studioNowISO()
		return nil
	})
	m.broadcast("job_update", finalJob)
	m.notifyIfIdle("AI 创作完成", fmt.Sprintf("%s 已出图 %d 项", finalJob.RecipeName, len(createdOutputIDs)))

	if settings.AutoArchiveQuark && len(createdOutputIDs) > 0 {
		idsCopy := append([]string(nil), createdOutputIDs...)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.archiveOutputsBatch(context.Background(), idsCopy, settings.QuarkParentFID)
		}()
	}
}

func (m *studioManager) SubmitAssetMigrations(ctx context.Context, assetIDs, filenames []string) ([]StudioAssetJob, []string, error) {
	m.StartBackground()
	if len(assetIDs) == 0 && len(filenames) == 0 {
		return nil, nil, &studioBadRequestError{Msg: "请至少选择一个要迁移的资产"}
	}
	seenKeys := make(map[string]struct{})
	resolved := make([]StudioAssetItem, 0, len(assetIDs)+len(filenames))
	addResolved := func(it StudioAssetItem) {
		key := strings.ToLower(it.ID + "|" + it.CanonicalFilename)
		if _, dup := seenKeys[key]; dup {
			return
		}
		seenKeys[key] = struct{}{}
		resolved = append(resolved, it)
	}
	for _, id := range assetIDs {
		if it, ok := m.catalog.FindAssetByID(id); ok {
			addResolved(it)
		} else if it, ok := m.catalog.FindAsset(id); ok {
			addResolved(it)
		}
	}
	for _, fn := range filenames {
		if it, ok := m.catalog.FindAsset(fn); ok {
			addResolved(it)
		}
	}
	if len(resolved) == 0 {
		return nil, nil, &studioBadRequestError{Msg: "未在资产库中找到选中的资产"}
	}

	created := make([]StudioAssetJob, 0, len(resolved))
	skipped := make([]string, 0)
	for _, asset := range resolved {
		if len(asset.Sources.GDrive) > 0 {
			skipped = append(skipped, asset.CanonicalFilename+" (已在 Google Drive)")
			continue
		}
		if len(asset.Sources.Quark) == 0 {
			skipped = append(skipped, asset.CanonicalFilename+" (缺少夸克源路径)")
			continue
		}
		if pending, _ := m.store.HasPendingAssetJob(ctx, asset.ID, asset.CanonicalFilename); pending {
			skipped = append(skipped, asset.CanonicalFilename+" (已在迁移队列中)")
			continue
		}
		targetRel := GDriveTargetRelForAsset(asset)
		ajob := StudioAssetJob{
			ID:               newStudioID("ajob"),
			AssetID:          asset.ID,
			Filename:         asset.CanonicalFilename,
			Family:           asset.Family,
			Role:             asset.Role,
			SizeBytes:        asset.SizeBytes,
			SizeHuman:        asset.SizeHuman,
			SourcePath:       asset.Sources.Quark[0],
			TargetGDrivePath: targetRel,
			Status:           jobStatusQueued,
			StageLabel:       "排队等待迁移…",
			ProgressPct:      0,
			CreatedAt:        studioNowISO(),
		}
		if err := m.store.CreateAssetJob(ctx, ajob); err != nil {
			return created, skipped, err
		}
		m.broadcast("asset_job_update", ajob)

		select {
		case m.assetJobCh <- ajob.ID:
			created = append(created, ajob)
		default:
			failedJob, _ := m.store.UpdateAssetJob(ctx, ajob.ID, func(j *StudioAssetJob) error {
				j.Status = jobStatusFailed
				j.StageLabel = "迁移队列已满"
				j.Error = "迁移队列已满，请稍后再试"
				j.FinishedAt = studioNowISO()
				return nil
			})
			m.broadcast("asset_job_update", failedJob)
			return created, skipped, &studioUnavailableError{Msg: "资产迁移队列已满"}
		}
	}
	return created, skipped, nil
}

func (m *studioManager) CancelAssetJob(ctx context.Context, id string) (StudioAssetJob, error) {
	job, err := m.store.GetAssetJob(ctx, id)
	if err != nil {
		return StudioAssetJob{}, err
	}
	switch job.Status {
	case jobStatusDone, jobStatusFailed, jobStatusCancelled:
		return job, nil
	}

	m.mu.Lock()
	cancel := m.activeCancels[id]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	updated, err := m.store.UpdateAssetJob(ctx, id, func(j *StudioAssetJob) error {
		if j.Status == jobStatusDone || j.Status == jobStatusFailed {
			return nil
		}
		j.Status = jobStatusCancelled
		j.StageLabel = "已取消"
		j.FinishedAt = studioNowISO()
		return nil
	})
	if err != nil {
		return StudioAssetJob{}, err
	}
	m.broadcast("asset_job_update", updated)
	return updated, nil
}

func (m *studioManager) assetWorkerLoop() {
	defer m.wg.Done()
	for {
		select {
		case <-m.stopCh:
			return
		case jobID := <-m.assetJobCh:
			m.executeAssetJob(jobID)
		}
	}
}

func (m *studioManager) executeAssetJob(jobID string) {
	ctx := context.Background()
	job, err := m.store.GetAssetJob(ctx, jobID)
	if err != nil || job.Status == jobStatusCancelled {
		return
	}

	jobCtx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.activeCancels[jobID] = cancel
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		delete(m.activeCancels, jobID)
		m.mu.Unlock()
	}()

	started, _ := m.store.UpdateAssetJob(ctx, jobID, func(j *StudioAssetJob) error {
		if j.Status == jobStatusCancelled {
			return nil
		}
		j.Status = jobStatusRunning
		j.StageLabel = "启动迁移器…"
		j.ProgressPct = 2
		j.StartedAt = studioNowISO()
		return nil
	})
	if started.Status == jobStatusCancelled {
		return
	}
	m.broadcast("asset_job_update", started)

	args := []string{
		"migrate-gdrive",
		"--asset-id", job.AssetID,
		"--filename", job.Filename,
		"--quark-path", job.SourcePath,
		"--target-rel", job.TargetGDrivePath,
		"--size-bytes", fmt.Sprintf("%d", job.SizeBytes),
		"--hub-dir", m.catalog.HubDir(),
	}
	var lastErrMsg string
	runErr := m.runnerCmd(jobCtx, args, func(line string) {
		var ev struct {
			Event   string `json:"event"`
			Status  string `json:"status"`
			Label   string `json:"label"`
			Pct     int    `json:"pct"`
			Speed   string `json:"speed"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			return
		}
		switch ev.Event {
		case "stage", "progress":
			u, uerr := m.store.UpdateAssetJob(ctx, jobID, func(j *StudioAssetJob) error {
				if j.Status == jobStatusCancelled {
					return nil
				}
				if ev.Status != "" {
					j.Status = ev.Status
				}
				if ev.Label != "" {
					j.StageLabel = ev.Label
				}
				if ev.Pct > 0 {
					j.ProgressPct = ev.Pct
				}
				if ev.Speed != "" {
					j.SpeedText = ev.Speed
				}
				return nil
			})
			if uerr == nil {
				m.broadcast("asset_job_update", u)
			}
		case "error":
			lastErrMsg = ev.Message
		}
	})

	curJob, _ := m.store.GetAssetJob(ctx, jobID)
	if curJob.Status == jobStatusCancelled || jobCtx.Err() == context.Canceled {
		finalJob, _ := m.store.UpdateAssetJob(ctx, jobID, func(j *StudioAssetJob) error {
			j.Status = jobStatusCancelled
			j.StageLabel = "已取消"
			if j.FinishedAt == "" {
				j.FinishedAt = studioNowISO()
			}
			return nil
		})
		m.broadcast("asset_job_update", finalJob)
		return
	}

	if runErr != nil || lastErrMsg != "" {
		msg := lastErrMsg
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		finalJob, _ := m.store.UpdateAssetJob(ctx, jobID, func(j *StudioAssetJob) error {
			j.Status = jobStatusFailed
			j.StageLabel = "迁移失败"
			j.Error = msg
			j.FinishedAt = studioNowISO()
			return nil
		})
		m.broadcast("asset_job_update", finalJob)
		return
	}

	finalJob, _ := m.store.UpdateAssetJob(ctx, jobID, func(j *StudioAssetJob) error {
		j.Status = jobStatusDone
		j.StageLabel = "已迁移至 Google Drive"
		j.ProgressPct = 100
		j.SpeedText = ""
		j.FinishedAt = studioNowISO()
		return nil
	})
	m.broadcast("asset_job_update", finalJob)

	cat := m.catalog.Get(true)
	m.broadcast("catalog_updated", map[string]any{
		"summary":        cat.Summary,
		"families":       cat.Families,
		"assetsByFamily": cat.AssetsByFamily,
	})
}

func (m *studioManager) archiveOutputsBatch(ctx context.Context, outputIDs []string, parentFID string) {
	for _, id := range outputIDs {
		_ = m.ArchiveOutput(ctx, id, parentFID)
	}
}

func (m *studioManager) ArchiveOutput(ctx context.Context, outputID, parentFID string) error {
	out, err := m.store.GetOutput(ctx, outputID)
	if err != nil {
		return err
	}
	if out.LocalPruned || out.LocalPath == "" {
		return &studioBadRequestError{Msg: "本地原图已清理，无法上传归档"}
	}
	if _, err := os.Stat(out.LocalPath); err != nil {
		return &studioBadRequestError{Msg: "本地原图不存在: " + out.LocalPath}
	}
	if strings.TrimSpace(parentFID) == "" {
		if st, serr := m.store.LoadSettings(ctx); serr == nil {
			parentFID = st.QuarkParentFID
		}
	}
	_ = m.store.UpdateOutputArchive(ctx, outputID, quarkStatusPending, "", "")
	if updated, gerr := m.store.GetOutput(ctx, outputID); gerr == nil {
		m.broadcast("output_ready", updated)
	}

	args := []string{"archive-quark"}
	if strings.TrimSpace(parentFID) != "" {
		args = append(args, "--parent-fid", strings.TrimSpace(parentFID))
	}
	args = append(args, out.LocalPath)

	aCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var lastLine string
	err = m.runnerCmd(aCtx, args, func(line string) { lastLine = line })
	if err != nil {
		_ = m.store.UpdateOutputArchive(ctx, outputID, quarkStatusFailed, "", err.Error())
		if updated, gerr := m.store.GetOutput(ctx, outputID); gerr == nil {
			m.broadcast("output_ready", updated)
		}
		return err
	}
	qPath := "Quark:" + out.Filename
	if lastLine != "" {
		var res struct {
			Stdout string `json:"stdout"`
		}
		if json.Unmarshal([]byte(lastLine), &res) == nil && res.Stdout != "" {
			qPath = out.Filename
		}
	}
	_ = m.store.UpdateOutputArchive(ctx, outputID, quarkStatusArchived, qPath, "")
	if updated, gerr := m.store.GetOutput(ctx, outputID); gerr == nil {
		m.broadcast("output_ready", updated)
	}
	return nil
}

func (m *studioManager) DeleteOutput(ctx context.Context, outputID string) error {
	out, err := m.store.GetOutput(ctx, outputID)
	if err != nil {
		return err
	}
	if out.LocalPath != "" {
		_ = os.Remove(out.LocalPath)
	}
	return m.store.DeleteOutput(ctx, outputID)
}

// DeleteOutputsBatch deletes up to 500 outputs by ID (local files + DB rows) and broadcasts sync metadata.
func (m *studioManager) DeleteOutputsBatch(ctx context.Context, ids []string) ([]string, int64, error) {
	seen := make(map[string]struct{}, len(ids))
	clean := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 || len(clean) > 500 {
		return nil, 0, fmt.Errorf("studio: batch delete requires 1 to 500 output ids (got %d)", len(clean))
	}

	deleted := make([]string, 0, len(clean))
	var freedBytes int64
	for _, id := range clean {
		out, err := m.store.GetOutput(ctx, id)
		if err != nil {
			if errors.Is(err, errStudioNotFound) {
				continue
			}
			return deleted, freedBytes, err
		}
		if out.LocalPath != "" {
			if info, statErr := os.Stat(out.LocalPath); statErr == nil && !info.IsDir() {
				freedBytes += info.Size()
			}
			_ = os.Remove(out.LocalPath)
		}
		if err := m.store.DeleteOutput(ctx, id); err != nil {
			if errors.Is(err, errStudioNotFound) {
				continue
			}
			return deleted, freedBytes, err
		}
		deleted = append(deleted, id)
	}

	total, _ := m.store.CountOutputs(ctx, "", "")
	if len(deleted) > 0 {
		m.broadcast("outputs_deleted", map[string]any{
			"ids":        deleted,
			"count":      len(deleted),
			"freedBytes": freedBytes,
			"freedHuman": formatBytesHuman(freedBytes),
			"total":      total,
			"cacheStats": m.GetCacheStats(ctx),
		})
	}
	return deleted, freedBytes, nil
}

func (m *studioManager) GetCacheStats(ctx context.Context) StudioCacheStats {
	settings, _ := m.store.LoadSettings(ctx)
	outBytes := dirSizeBytes(m.studioSubdir("outputs"))
	upBytes := dirSizeBytes(m.studioSubdir("uploads"))
	total := outBytes + upBytes

	prunable, _ := m.store.ListPrunableArchivedOutputs(ctx)
	allOuts, _ := m.store.ListOutputs(ctx, 200, 0, "", "")
	archivable := 0
	for _, o := range allOuts {
		if !o.LocalPruned && o.QuarkStatus != quarkStatusArchived {
			archivable++
		}
	}
	return StudioCacheStats{
		OutputsBytes:    outBytes,
		UploadsBytes:    upBytes,
		TotalBytes:      total,
		TotalHuman:      formatBytesHuman(total),
		QuotaMB:         settings.LocalCacheMaxMB,
		ArchivableCount: archivable,
		PrunableCount:   len(prunable),
	}
}

func (m *studioManager) PruneArchivedOutputs(ctx context.Context) (int, int64, error) {
	items, err := m.store.ListPrunableArchivedOutputs(ctx)
	if err != nil {
		return 0, 0, err
	}
	count := 0
	var reclaimed int64
	for _, item := range items {
		if item.LocalPath != "" {
			if st, err := os.Stat(item.LocalPath); err == nil {
				reclaimed += st.Size()
			}
			_ = os.Remove(item.LocalPath)
		}
		if err := m.store.MarkOutputPruned(ctx, item.ID); err == nil {
			count++
		}
	}
	return count, reclaimed, nil
}

var validBailianModelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func normalizeReverseStyle(raw string) string {
	switch strings.TrimSpace(raw) {
	case "en_natural", "en_tags", "zh_natural":
		return strings.TrimSpace(raw)
	default:
		return "zh_natural"
	}
}

func validateBailianModelID(model string) (string, error) {
	m := strings.TrimSpace(model)
	if m == "" {
		return "", nil
	}
	if !validBailianModelRe.MatchString(m) {
		return "", &studioBadRequestError{Msg: "模型名称格式无效，仅允许字母、数字及 . _ : / -"}
	}
	return m, nil
}

func (m *studioManager) resolveCopilotChannel(ctx context.Context, channelID, capability, actionLabel string) (StudioSettings, StudioBailianChannel, error) {
	settings, _ := m.store.LoadSettings(ctx)
	st := m.bailian.Inspect(ctx, settings.DefaultBailianChannel)
	fallbackID := strings.TrimSpace(settings.CopilotProvider)
	if strings.EqualFold(fallbackID, "colab_gpu") {
		fallbackID = ""
	}
	if fallbackID == "" {
		fallbackID = settings.DefaultBailianChannel
	}
	ch, ok := ResolveStudioBailianChannel(st.Channels, channelID, fallbackID)
	if !ok {
		if strings.TrimSpace(channelID) != "" {
			return settings, StudioBailianChannel{}, &studioBadRequestError{Msg: fmt.Sprintf("未找到百炼通道: %s", channelID)}
		}
		return settings, StudioBailianChannel{}, &studioUnavailableError{Msg: fmt.Sprintf("未找到可用于%s的百炼通道", actionLabel)}
	}
	if !ch.Online {
		return settings, ch, &studioUnavailableError{Msg: fmt.Sprintf("通道「%s」当前不可用: %s", ch.Label, ch.HealthDetail)}
	}
	if okCap, msg := CheckChannelCapability(ch, capability); !okCap {
		return settings, ch, &studioConflictError{Payload: map[string]any{
			"error":                 msg,
			"requiresChannelSwitch": true,
			"suggestedChannel":      "default",
			"capability":            capability,
		}}
	}
	return settings, ch, nil
}

func (m *studioManager) runBailianCopilotCmd(ctx context.Context, ch StudioBailianChannel, args []string, errPrefix string, timeout time.Duration) (string, error) {
	blBin := m.bailian.blPath
	if blBin == "" {
		blBin = "bl"
	}
	cCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cCtx, blBin, args...)
	cmd.Env = buildBailianExecEnv(ch)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = strings.TrimSpace(outBuf.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s: %s", errPrefix, msg)
	}
	text := extractBailianChatText(outBuf.Bytes())
	if text == "" {
		return "", fmt.Errorf("%s: 模型未返回有效结果", errPrefix)
	}
	return text, nil
}

func (m *studioManager) validateStudioImagePath(rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", &studioBadRequestError{Msg: "请先选择要反推的图片"}
	}
	clean := filepath.Clean(p)
	allowed := false
	for _, root := range []string{m.studioSubdir("uploads"), m.studioSubdir("outputs")} {
		cleanRoot := filepath.Clean(root)
		rel, err := filepath.Rel(cleanRoot, clean)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", &studioBadRequestError{Msg: "仅支持反推 Studio 上传或画廊生成的图片"}
	}
	ext := strings.ToLower(filepath.Ext(clean))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp":
	default:
		return "", &studioBadRequestError{Msg: "仅支持 PNG / JPG / WEBP 图片"}
	}
	fi, err := os.Stat(clean)
	if err != nil || fi.IsDir() {
		return "", &studioBadRequestError{Msg: "图片文件不存在或不可读取"}
	}
	if fi.Size() <= 0 || fi.Size() > 20<<20 {
		return "", &studioBadRequestError{Msg: "图片大小超出限制 (最大 20MB)"}
	}
	return clean, nil
}

// prepareVisionImage downscales large local images before passing them to `bl vision describe`
// so phone photos compress quickly without exceeding payload limits.
func prepareVisionImage(srcPath string) (string, func(), error) {
	return prepareVisionImageMaxEdge(srcPath, 1600, 2<<20)
}

func prepareVisionImageMaxEdge(srcPath string, maxEdge int, forceMaxBytes int64) (string, func(), error) {
	noop := func() {}
	fi, err := os.Stat(srcPath)
	if err != nil {
		return srcPath, noop, nil
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return srcPath, noop, nil
	}
	defer f.Close()

	srcImg, _, err := image.Decode(f)
	if err != nil {
		return srcPath, noop, nil
	}
	b := srcImg.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return srcPath, noop, nil
	}
	if maxEdge <= 0 {
		maxEdge = 1600
	}
	if w <= maxEdge && h <= maxEdge && fi.Size() <= forceMaxBytes {
		return srcPath, noop, nil
	}
	var outImg image.Image = srcImg
	if w > maxEdge || h > maxEdge {
		dstW, dstH := w, h
		if w >= h {
			dstW = maxEdge
			dstH = int(float64(h) * float64(maxEdge) / float64(w))
		} else {
			dstH = maxEdge
			dstW = int(float64(w) * float64(maxEdge) / float64(h))
		}
		if dstW < 1 {
			dstW = 1
		}
		if dstH < 1 {
			dstH = 1
		}
		outImg = resizeBilinear(srcImg, dstW, dstH)
	}
	tmp, err := os.CreateTemp("", "grock-vision-*.jpg")
	if err != nil {
		return srcPath, noop, nil
	}
	tmpPath := tmp.Name()
	if err := jpeg.Encode(tmp, outImg, &jpeg.Options{Quality: 88}); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return srcPath, noop, nil
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return srcPath, noop, nil
	}
	return tmpPath, func() { _ = os.Remove(tmpPath) }, nil
}

func buildReversePromptInstruction(style, extra, recipeHint string) string {
	var b strings.Builder
	switch style {
	case "en_natural":
		b.WriteString("You are an expert AI image prompt engineer. Analyze this image thoroughly and reverse-engineer a high-precision English natural-language image generation prompt (suitable for Flux, Z-Image, Krea2, etc.). Describe: subject appearance, age, expression and pose; clothing fabrics, folds and accessories; foreground/background environment; camera angle, framing, focal length and depth of field; lighting direction, color temperature and shadow quality; photographic or artistic medium texture. Output ONLY the final prompt text with no titles, explanations, markdown code blocks or quotes.")
	case "en_tags":
		b.WriteString("You are an expert Danbooru/SDXL image tagger. Analyze this image and output concise comma-separated English prompt tags ordered by importance: subject count and appearance, pose and expression, clothing and accessories, setting/background, lighting and color palette, camera shot/angle, medium/style quality. Output ONLY the comma-separated English tags with no explanations, numbering, markdown or quotes.")
	default:
		b.WriteString("你是资深 AI 绘画与摄影提示词反推专家。请仔细分析这张图片的全部视觉要素，反推出一段可直接用于千问 2.1 / MOSS / ZIT / Krea2 / 百炼等模型的详尽中文自然语言生图提示词。需涵盖：主体外貌特征、神态动作与构图视角；服装材质纹理与配饰细节；环境场景、空间层次与背景元素；光线方向、明暗对比、色彩氛围与镜头景深质感。只输出最终提示词正文，不要任何标题、分点序号、解释或引号。")
	}
	if rh := strings.TrimSpace(recipeHint); rh != "" {
		b.WriteString("\n目标生图配方参考：")
		b.WriteString(rh)
	}
	if ex := strings.TrimSpace(extra); ex != "" {
		b.WriteString("\n用户补充反推要求：")
		b.WriteString(ex)
	}
	return b.String()
}

func normalizeEnhanceStyle(style string) string {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "zh_rich", "":
		return "zh_rich"
	case "en_natural":
		return "en_natural"
	case "detail_light":
		return "detail_light"
	case "concise":
		return "concise"
	default:
		return "zh_rich"
	}
}

func buildEnhancePromptPrompts(style, rawPrompt, extra, recipeHint string) (string, string) {
	var sysPrompt string
	switch normalizeEnhanceStyle(style) {
	case "en_natural":
		sysPrompt = "You are an expert AI image prompt engineer. Rewrite, translate (if needed), and enrich the user's description into a vivid, coherent, high-precision English natural-language image generation prompt (suitable for Flux, Z-Image, Krea2, MOSS, etc.), specifying subject details, expression/pose, wardrobe textures, environment depth, lighting direction, color palette, and lens aesthetics. Output ONLY the final prompt text with no titles, markdown, explanations or quotes."
	case "detail_light":
		sysPrompt = "你是资深 AI 绘画提示词与摄影灯光师。请严格保留用户原本的画面主体与语言风格，重点补充环境光影方向、冷暖对比、材质肌理细节、构图视角与景深空气感，使画面更有高级摄影/绘画质感。只输出最终提示词正文，不要任何解释、标题或引号。"
	case "concise":
		sysPrompt = "你是 AI 生图提示词精炼专家。请在保留核心主体、动作与氛围的前提下，去除冗余修饰、重复词和相互冲突的形容词，重组为结构清晰、权重紧凑的高效生图提示词。只输出最终提示词正文，不要任何解释、标题或引号。"
	default:
		sysPrompt = "你是资深 AI 生图提示词专家。请将用户的简短描述润色扩写为画面细节丰富、光影质感明确、镜头语言自然、可直接用于千问 2.1 / MOSS / ZIT / Krea2 / 百炼等模型的中文高质量提示词。只输出最终提示词正文，不要任何解释、标题或引号。"
	}
	var ub strings.Builder
	if rh := strings.TrimSpace(recipeHint); rh != "" {
		ub.WriteString("目标配方：")
		ub.WriteString(rh)
		ub.WriteString("\n")
	}
	if ex := strings.TrimSpace(extra); ex != "" {
		ub.WriteString("额外润色要求：")
		ub.WriteString(ex)
		ub.WriteString("\n")
	}
	ub.WriteString("原始描述：")
	ub.WriteString(rawPrompt)
	return sysPrompt, ub.String()
}

func (m *studioManager) EnhancePrompt(ctx context.Context, prompt, channelID, model, style, extra, recipeHint, gpuType, requestID string) (StudioReversePromptResult, error) {
	rawPrompt := strings.TrimSpace(prompt)
	if rawPrompt == "" {
		return StudioReversePromptResult{}, &studioBadRequestError{Msg: "请先输入基础画面想法"}
	}
	settings, _ := m.store.LoadSettings(ctx)
	normStyle := normalizeEnhanceStyle(style)
	if strings.TrimSpace(style) == "" && strings.TrimSpace(settings.CopilotEnhanceStyle) != "" {
		normStyle = normalizeEnhanceStyle(settings.CopilotEnhanceStyle)
	}

	// Empty channelID falls back to Bailian even when CopilotProvider=="colab_gpu";
	// only an explicit "colab_gpu" channel runs locally on Colab GPU.
	if strings.EqualFold(strings.TrimSpace(channelID), "colab_gpu") {
		usedModel, err := m.resolveColabEnhanceModel(model)
		if err != nil {
			return StudioReversePromptResult{}, err
		}
		return m.runColabEnhanceCore(ctx, rawPrompt, usedModel, normStyle, extra, recipeHint, gpuType, requestID, "", false)
	}

	settings, ch, err := m.resolveCopilotChannel(ctx, channelID, "text.chat", "润色")
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	usedModel := strings.TrimSpace(model)
	if usedModel == "" {
		if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(settings.CopilotTextModel)), ".gguf") {
			usedModel = strings.TrimSpace(settings.CopilotTextModel)
		}
	}
	if usedModel == "" {
		usedModel = strings.TrimSpace(ch.DefaultTextModel)
	}
	usedModel, err = validateBailianModelID(usedModel)
	if err != nil {
		return StudioReversePromptResult{}, err
	}

	if m.blEnhance != nil {
		res, err := m.blEnhance(ctx, ch, rawPrompt, usedModel, recipeHint)
		return StudioReversePromptResult{
			Prompt:       res,
			ChannelID:    ch.ID,
			ChannelLabel: ch.Label,
			Model:        usedModel,
			Style:        normStyle,
		}, err
	}

	sysPrompt, userMsg := buildEnhancePromptPrompts(normStyle, rawPrompt, extra, recipeHint)
	args := []string{"--config", ch.ID, "text", "chat"}
	if usedModel != "" {
		args = append(args, "--model", usedModel)
	}
	args = append(args,
		"--system", sysPrompt,
		"--message", userMsg,
		"--enable-search", "false",
		"--enable-thinking", "false",
		"--no-stream",
		"--output", "json",
	)
	text, err := m.runBailianCopilotCmd(ctx, ch, args, "提示词润色失败", 45*time.Second)
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	return StudioReversePromptResult{
		Prompt:       text,
		ChannelID:    ch.ID,
		ChannelLabel: ch.Label,
		Model:        usedModel,
		Style:        normStyle,
	}, nil
}

// StudioReversePromptResult carries reverse-engineered or enhanced prompt output and execution metadata.
type StudioReversePromptResult struct {
	Prompt       string `json:"prompt"`
	ChannelID    string `json:"channelId"`
	ChannelLabel string `json:"channelLabel"`
	Model        string `json:"model"`
	Style        string `json:"style"`
	GPUType      string `json:"gpuType,omitempty"`
	SessionName  string `json:"sessionName,omitempty"`
	HotHit       bool   `json:"hotHit,omitempty"`
}

// StudioReverseTask tracks an asynchronous Colab GPU local reverse/enhance task.
type StudioReverseTask struct {
	ID          string                     `json:"id"`
	Kind        string                     `json:"kind,omitempty"` // "reverse" | "enhance"
	RequestID   string                     `json:"requestId,omitempty"`
	Status      string                     `json:"status"` // "running" | "done" | "failed" | "cancelled"
	StageLabel  string                     `json:"stageLabel"`
	ProgressPct int                        `json:"progressPct"`
	ChannelID   string                     `json:"channelId"`
	Model       string                     `json:"model,omitempty"`
	GPUType     string                     `json:"gpuType,omitempty"`
	Result      *StudioReversePromptResult `json:"result,omitempty"`
	Error       string                     `json:"error,omitempty"`
	CreatedAt   string                     `json:"createdAt"`
	UpdatedAt   string                     `json:"updatedAt"`
}

func cloneReverseTaskValue(t *StudioReverseTask) StudioReverseTask {
	if t == nil {
		return StudioReverseTask{}
	}
	cp := *t
	if t.Result != nil {
		rc := *t.Result
		cp.Result = &rc
	}
	return cp
}

func (m *studioManager) ReversePrompt(ctx context.Context, imagePath, channelID, model, style, extra, recipeHint, gpuType, requestID string) (StudioReversePromptResult, error) {
	cleanPath, err := m.validateStudioImagePath(imagePath)
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	settings, _ := m.store.LoadSettings(ctx)
	normStyle := normalizeReverseStyle(style)
	if strings.TrimSpace(style) == "" && strings.TrimSpace(settings.CopilotReverseStyle) != "" {
		normStyle = normalizeReverseStyle(settings.CopilotReverseStyle)
	}

	effChannel := strings.TrimSpace(channelID)
	if effChannel == "" && strings.EqualFold(strings.TrimSpace(settings.CopilotProvider), "colab_gpu") {
		effChannel = "colab_gpu"
	}
	if strings.EqualFold(effChannel, "colab_gpu") {
		return m.reversePromptColab(ctx, cleanPath, model, normStyle, extra, recipeHint, gpuType, requestID)
	}

	settings, ch, err := m.resolveCopilotChannel(ctx, channelID, "vision.describe", "反推提示词")
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	usedModel := strings.TrimSpace(model)
	if usedModel == "" && (strings.TrimSpace(channelID) == "" || channelID == settings.CopilotProvider) {
		if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(settings.CopilotVisionModel)), ".gguf") {
			usedModel = strings.TrimSpace(settings.CopilotVisionModel)
		}
	}
	if usedModel == "" {
		usedModel = strings.TrimSpace(ch.DefaultVisionModel)
	}
	usedModel, err = validateBailianModelID(usedModel)
	if err != nil {
		return StudioReversePromptResult{}, err
	}

	if m.blReverse != nil {
		res, err := m.blReverse(ctx, ch, cleanPath, usedModel, normStyle, strings.TrimSpace(extra), recipeHint)
		return StudioReversePromptResult{
			Prompt:       res,
			ChannelID:    ch.ID,
			ChannelLabel: ch.Label,
			Model:        usedModel,
			Style:        normStyle,
		}, err
	}

	sendPath, cleanup, err := prepareVisionImage(cleanPath)
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	defer cleanup()

	instruction := buildReversePromptInstruction(normStyle, extra, recipeHint)
	args := []string{"--config", ch.ID, "vision", "describe", "--image", sendPath}
	if usedModel != "" {
		args = append(args, "--model", usedModel)
	}
	args = append(args, "--prompt", instruction, "--output", "json")
	text, err := m.runBailianCopilotCmd(ctx, ch, args, "提示词反推失败", 60*time.Second)
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	return StudioReversePromptResult{
		Prompt:       text,
		ChannelID:    ch.ID,
		ChannelLabel: ch.Label,
		Model:        usedModel,
		Style:        normStyle,
	}, nil
}

func (m *studioManager) resolveColabGGUFModel(model string, listFn func() []StudioColabVLMOption, errLabel string) (string, error) {
	usedModel := strings.TrimSpace(model)
	if usedModel == "" {
		cands := listFn()
		if len(cands) > 0 {
			usedModel = cands[0].Filename
		}
	}
	if usedModel == "" {
		usedModel = "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf"
	}
	if strings.ContainsAny(usedModel, `/\`) || strings.Contains(usedModel, "..") {
		return "", &studioBadRequestError{Msg: errLabel + "文件名格式无效"}
	}
	return usedModel, nil
}

func (m *studioManager) resolveColabVLMModel(model string) (string, error) {
	return m.resolveColabGGUFModel(model, m.catalog.ListColabVLMModels, "本地 VLM 模型")
}

func (m *studioManager) resolveColabEnhanceModel(model string) (string, error) {
	return m.resolveColabGGUFModel(model, m.catalog.ListColabEnhanceModels, "本地润色模型")
}

func (m *studioManager) effectiveColabReverseGPU(ctx context.Context, gpuType string, lease *StudioGPULease, settings StudioSettings) string {
	if effGPU := strings.ToUpper(strings.TrimSpace(gpuType)); effGPU != "" {
		return effGPU
	}
	if lease == nil {
		lease, _ = m.store.GetActiveLease(ctx)
	}
	if lease != nil && lease.Status != leaseStatusStopped && lease.GPUType != "" {
		return strings.ToUpper(strings.TrimSpace(lease.GPUType))
	}
	if strings.TrimSpace(settings.DefaultGPU) != "" {
		return strings.ToUpper(strings.TrimSpace(settings.DefaultGPU))
	}
	return "L4"
}

func (m *studioManager) StartColabReverseTask(ctx context.Context, imagePath, model, style, extra, recipeHint, gpuType, requestID string) (StudioReverseTask, error) {
	cleanPath, err := m.validateStudioImagePath(imagePath)
	if err != nil {
		return StudioReverseTask{}, err
	}
	usedModel, err := m.resolveColabVLMModel(model)
	if err != nil {
		return StudioReverseTask{}, err
	}
	settings, _ := m.store.LoadSettings(ctx)
	normStyle := normalizeReverseStyle(style)
	if strings.TrimSpace(style) == "" && strings.TrimSpace(settings.CopilotReverseStyle) != "" {
		normStyle = normalizeReverseStyle(settings.CopilotReverseStyle)
	}
	return m.startColabLlamaTask(ctx, "reverse", usedModel, gpuType, requestID, func(bgCtx context.Context, effGPU, taskID string) (StudioReversePromptResult, error) {
		return m.runColabReverseCore(bgCtx, cleanPath, usedModel, normStyle, extra, recipeHint, effGPU, requestID, taskID, true)
	})
}

func (m *studioManager) StartColabEnhanceTask(ctx context.Context, prompt, model, style, extra, recipeHint, gpuType, requestID string) (StudioReverseTask, error) {
	rawPrompt := strings.TrimSpace(prompt)
	if rawPrompt == "" {
		return StudioReverseTask{}, &studioBadRequestError{Msg: "请先输入基础画面想法"}
	}
	usedModel, err := m.resolveColabEnhanceModel(model)
	if err != nil {
		return StudioReverseTask{}, err
	}
	settings, _ := m.store.LoadSettings(ctx)
	normStyle := normalizeEnhanceStyle(style)
	if strings.TrimSpace(style) == "" && strings.TrimSpace(settings.CopilotEnhanceStyle) != "" {
		normStyle = normalizeEnhanceStyle(settings.CopilotEnhanceStyle)
	}
	return m.startColabLlamaTask(ctx, "enhance", usedModel, gpuType, requestID, func(bgCtx context.Context, effGPU, taskID string) (StudioReversePromptResult, error) {
		return m.runColabEnhanceCore(bgCtx, rawPrompt, usedModel, normStyle, extra, recipeHint, effGPU, requestID, taskID, true)
	})
}

func (m *studioManager) startColabLlamaTask(
	ctx context.Context,
	kind, usedModel, gpuType, requestID string,
	runFn func(bgCtx context.Context, effGPU, taskID string) (StudioReversePromptResult, error),
) (StudioReverseTask, error) {
	m.StartBackground()
	settings, _ := m.store.LoadSettings(ctx)
	lease, _ := m.store.GetActiveLease(ctx)
	effGPU := m.effectiveColabReverseGPU(ctx, gpuType, lease, settings)

	isEnh := kind == "enhance"
	prefix := "rtask"
	doneEvent, failEvent := "reverse_done", "reverse_failed"
	doneLabel, failLabel, cancelLabel := "反推完成", "反推失败", "已取消反推"
	if isEnh {
		prefix = "etask"
		doneEvent, failEvent = "enhance_done", "enhance_failed"
		doneLabel, failLabel, cancelLabel = "润色完成", "润色失败", "已取消润色"
	}

	now := studioNowISO()
	taskID := newStudioID(prefix)
	var bgCtx context.Context
	var cancel context.CancelFunc
	var initSnap StudioReverseTask

	m.mu.Lock()
	select {
	case <-m.stopCh:
		m.mu.Unlock()
		return StudioReverseTask{}, errors.New("Studio 服务正在关闭")
	default:
	}
	slot := m.slotForGPULocked(effGPU)
	if slot.activeJobID != "" {
		m.mu.Unlock()
		return StudioReverseTask{}, &studioConflictError{Payload: map[string]any{
			"error":   fmt.Sprintf("Colab %s 显卡正在出图中，请等待当前批次完成，或切换其他空闲显卡 / 百炼通道秒出", effGPU),
			"gpuBusy": true,
			"gpuType": effGPU,
		}}
	}
	if slot.copilotBusy {
		activeID, activeKind := "", ""
		for _, t := range m.reverseTasks {
			if t.Status == "running" && strings.EqualFold(t.GPUType, effGPU) {
				activeID = t.ID
				activeKind = t.Kind
				break
			}
		}
		m.mu.Unlock()
		msg := fmt.Sprintf("当前 %s 显卡已有一个本地反推正在执行，请稍候…", effGPU)
		if activeKind == "enhance" {
			msg = fmt.Sprintf("当前 %s 显卡已有一个本地润色正在执行，请稍候…", effGPU)
		} else if isEnh && activeID != "" {
			msg = fmt.Sprintf("当前 %s 显卡正在执行本地反推，请稍候或切换其他显卡 / 百炼通道…", effGPU)
		}
		payload := map[string]any{
			"error":   msg,
			"gpuBusy": true,
			"gpuType": effGPU,
		}
		if activeID != "" {
			payload["activeTaskId"] = activeID
		}
		if activeKind != "" {
			payload["activeTaskKind"] = activeKind
		}
		return StudioReverseTask{}, &studioConflictError{Payload: payload}
	}
	if len(m.reverseTasks) > 20 {
		for k, v := range m.reverseTasks {
			if v.Status != "running" {
				delete(m.reverseTasks, k)
			}
			if len(m.reverseTasks) <= 20 {
				break
			}
		}
	}
	slot.copilotBusy = true
	bgCtx, cancel = context.WithTimeout(context.Background(), 15*time.Minute)
	task := &StudioReverseTask{
		ID:          taskID,
		Kind:        kind,
		RequestID:   strings.TrimSpace(requestID),
		Status:      "running",
		StageLabel:  "排队连接 Colab GPU…",
		ProgressPct: 5,
		ChannelID:   "colab_gpu",
		Model:       usedModel,
		GPUType:     effGPU,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	m.reverseTasks[taskID] = task
	m.reverseCancels[taskID] = cancel
	initSnap = cloneReverseTaskValue(task)
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			m.wg.Done()
		}()
		res, runErr := runFn(bgCtx, effGPU, taskID)
		finNow := studioNowISO()
		var finSnap StudioReverseTask
		var alreadyCancelled bool

		m.mu.Lock()
		delete(m.reverseCancels, taskID)
		m.slotForGPULocked(effGPU).copilotBusy = false
		if t, ok := m.reverseTasks[taskID]; ok {
			alreadyCancelled = t.Status == "cancelled"
			if !alreadyCancelled {
				t.UpdatedAt = finNow
				if runErr == nil {
					rc := res
					t.Status = "done"
					t.StageLabel = doneLabel
					t.ProgressPct = 100
					t.Result = &rc
				} else if errors.Is(bgCtx.Err(), context.Canceled) {
					t.Status = "cancelled"
					t.StageLabel = "已取消"
					t.Error = cancelLabel
				} else {
					t.Status = "failed"
					t.StageLabel = failLabel
					t.Error = runErr.Error()
				}
			}
			finSnap = cloneReverseTaskValue(t)
		}
		m.mu.Unlock()

		if finSnap.ID != "" && !alreadyCancelled {
			if finSnap.Status == "done" {
				m.broadcast(doneEvent, finSnap)
			} else {
				m.broadcast(failEvent, finSnap)
			}
		}
	}()

	return initSnap, nil
}

func (m *studioManager) GetReverseTask(id string) (StudioReverseTask, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return StudioReverseTask{}, errStudioNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.reverseTasks[id]
	if !ok {
		return StudioReverseTask{}, errStudioNotFound
	}
	return cloneReverseTaskValue(t), nil
}

func (m *studioManager) getActiveLlamaTaskByKind(wantEnhance bool) *StudioReverseTask {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.reverseTasks {
		if t.Status != "running" {
			continue
		}
		isEnh := t.Kind == "enhance"
		if isEnh == wantEnhance {
			cp := cloneReverseTaskValue(t)
			return &cp
		}
	}
	return nil
}

func (m *studioManager) GetActiveReverseTask() *StudioReverseTask {
	return m.getActiveLlamaTaskByKind(false)
}

func (m *studioManager) GetActiveEnhanceTask() *StudioReverseTask {
	return m.getActiveLlamaTaskByKind(true)
}

func (m *studioManager) CancelReverseTask(id string) (StudioReverseTask, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return StudioReverseTask{}, errStudioNotFound
	}
	var cancel context.CancelFunc
	var snap StudioReverseTask
	var cancelledNow bool
	var failEvent string

	m.mu.Lock()
	t, ok := m.reverseTasks[id]
	if !ok {
		m.mu.Unlock()
		return StudioReverseTask{}, errStudioNotFound
	}
	if t.Kind == "enhance" {
		failEvent = "enhance_failed"
	} else {
		failEvent = "reverse_failed"
	}
	if t.Status == "running" {
		t.Status = "cancelled"
		t.StageLabel = "已取消"
		if t.Kind == "enhance" {
			t.Error = "已取消润色"
		} else {
			t.Error = "已取消反推"
		}
		t.UpdatedAt = studioNowISO()
		cancel = m.reverseCancels[id]
		cancelledNow = true
	}
	snap = cloneReverseTaskValue(t)
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cancelledNow {
		m.broadcast(failEvent, snap)
	}
	return snap, nil
}

func (m *studioManager) reversePromptColab(ctx context.Context, cleanPath, model, normStyle, extra, recipeHint, gpuType, requestID string) (StudioReversePromptResult, error) {
	usedModel, err := m.resolveColabVLMModel(model)
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	return m.runColabReverseCore(ctx, cleanPath, usedModel, normStyle, extra, recipeHint, gpuType, requestID, "", false)
}

type colabLlamaRunSpec struct {
	RunnerSubcmd        string
	ProgressEvent       string
	ResultEvent         string
	JobPrefix           string
	UsedModel           string
	NormStyle           string
	GPUType             string
	RequestID           string
	TaskID              string
	AlreadyReservedBusy bool
	ErrPrefix           string
	EmptyErr            string
	BuildSpec           func() map[string]any
}

func (m *studioManager) runColabReverseCore(ctx context.Context, cleanPath, usedModel, normStyle, extra, recipeHint, gpuType, requestID, taskID string, alreadyReservedBusy bool) (StudioReversePromptResult, error) {
	sendPath, cleanup, err := prepareVisionImageMaxEdge(cleanPath, 768, 384<<10)
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	defer cleanup()

	instruction := buildReversePromptInstruction(normStyle, extra, recipeHint)
	return m.runColabLlamaRunner(ctx, colabLlamaRunSpec{
		RunnerSubcmd:        "reverse-prompt-colab",
		ProgressEvent:       "reverse_progress",
		ResultEvent:         "reverse_result",
		JobPrefix:           "rev",
		UsedModel:           usedModel,
		NormStyle:           normStyle,
		GPUType:             gpuType,
		RequestID:           requestID,
		TaskID:              taskID,
		AlreadyReservedBusy: alreadyReservedBusy,
		ErrPrefix:           "Colab 本地反推失败",
		EmptyErr:            "Colab 本地反推未返回有效内容",
		BuildSpec: func() map[string]any {
			return map[string]any{
				"image_path":  sendPath,
				"instruction": instruction,
			}
		},
	})
}

func (m *studioManager) runColabEnhanceCore(ctx context.Context, rawPrompt, usedModel, normStyle, extra, recipeHint, gpuType, requestID, taskID string, alreadyReservedBusy bool) (StudioReversePromptResult, error) {
	sysPrompt, userMsg := buildEnhancePromptPrompts(normStyle, rawPrompt, extra, recipeHint)
	return m.runColabLlamaRunner(ctx, colabLlamaRunSpec{
		RunnerSubcmd:        "enhance-prompt-colab",
		ProgressEvent:       "enhance_progress",
		ResultEvent:         "enhance_result",
		JobPrefix:           "enh",
		UsedModel:           usedModel,
		NormStyle:           normStyle,
		GPUType:             gpuType,
		RequestID:           requestID,
		TaskID:              taskID,
		AlreadyReservedBusy: alreadyReservedBusy,
		ErrPrefix:           "Colab 本地润色失败",
		EmptyErr:            "Colab 本地润色未返回有效内容",
		BuildSpec: func() map[string]any {
			return map[string]any{
				"system_prompt": sysPrompt,
				"user_message":  userMsg,
			}
		},
	})
}

func (m *studioManager) runColabLlamaRunner(ctx context.Context, cfg colabLlamaRunSpec) (StudioReversePromptResult, error) {
	m.StartBackground()

	settings, _ := m.store.LoadSettings(ctx)
	effGPU := m.effectiveColabReverseGPU(ctx, cfg.GPUType, nil, settings)
	slot := m.slotForGPU(effGPU)

	if !cfg.AlreadyReservedBusy {
		m.mu.Lock()
		if slot.activeJobID != "" {
			m.mu.Unlock()
			return StudioReversePromptResult{}, &studioConflictError{Payload: map[string]any{
				"error":   fmt.Sprintf("Colab %s 显卡正在出图中，请等待当前批次完成，或切换其他空闲显卡 / 百炼通道秒出", effGPU),
				"gpuBusy": true,
				"gpuType": effGPU,
			}}
		}
		if slot.copilotBusy {
			m.mu.Unlock()
			return StudioReversePromptResult{}, &studioConflictError{Payload: map[string]any{
				"error":   fmt.Sprintf("当前 %s 显卡正在执行本地视觉/润色任务，请稍候…", effGPU),
				"gpuBusy": true,
				"gpuType": effGPU,
			}}
		}
		slot.copilotBusy = true
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			slot.copilotBusy = false
			m.mu.Unlock()
		}()
	}

	slot.opMu.Lock()
	defer slot.opMu.Unlock()

	m.mu.Lock()
	busyJob := slot.activeJobID
	m.mu.Unlock()
	if busyJob != "" {
		return StudioReversePromptResult{}, &studioConflictError{Payload: map[string]any{
			"error":   fmt.Sprintf("Colab %s 显卡正在出图中，请等待当前批次完成，或切换其他空闲显卡 / 百炼通道秒出", effGPU),
			"gpuBusy": true,
			"gpuType": effGPU,
		}}
	}

	lease, _ := m.store.GetActiveLeaseByGPU(ctx, effGPU)
	preferredSession := ""
	if lease != nil && lease.Status != leaseStatusStopped && strings.HasPrefix(lease.SessionName, "studio-") {
		if strings.EqualFold(lease.GPUType, effGPU) {
			preferredSession = lease.SessionName
		}
	}

	m.pauseLeaseTimer(effGPU)
	m.mu.Lock()
	slot.activeSess = preferredSession
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		slot.activeSess = ""
		m.mu.Unlock()
	}()

	runID := newStudioID(cfg.JobPrefix)
	runDir := m.studioSubdir("jobs", runID)
	_ = os.MkdirAll(runDir, 0o755)
	specPath := filepath.Join(runDir, "spec.json")
	logPath := filepath.Join(runDir, "runner.log")

	specObj := map[string]any{
		"model":         cfg.UsedModel,
		"gpu_type":      effGPU,
		"session_name":  preferredSession,
		"asset_hub_dir": m.catalog.HubDir(),
		"log_path":      logPath,
	}
	if cfg.BuildSpec != nil {
		for k, v := range cfg.BuildSpec() {
			specObj[k] = v
		}
	}
	specBytes, err := json.MarshalIndent(specObj, "", "  ")
	if err != nil {
		return StudioReversePromptResult{}, err
	}
	if err := os.WriteFile(specPath, append(specBytes, '\n'), 0o600); err != nil {
		return StudioReversePromptResult{}, err
	}
	defer os.RemoveAll(runDir)

	var lastErrMsg string
	var resultPrompt string
	var resultModel = cfg.UsedModel
	var resultGPU = effGPU
	var resultSession = preferredSession
	var resultHotHit bool

	rCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()

	runErr := m.runnerCmd(rCtx, []string{cfg.RunnerSubcmd, "--spec", specPath}, func(line string) {
		var ev struct {
			Event        string   `json:"event"`
			Label        string   `json:"label"`
			Pct          int      `json:"pct"`
			Message      string   `json:"message"`
			Prompt       string   `json:"prompt"`
			Model        string   `json:"model"`
			GPUType      string   `json:"gpu_type"`
			SessionName  string   `json:"session_name"`
			LoadedFamily string   `json:"loaded_family"`
			LoadedModels []string `json:"loaded_models"`
			Status       string   `json:"status"`
			HotHit       bool     `json:"hot_hit"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			return
		}
		switch ev.Event {
		case "stage":
			if cfg.TaskID != "" {
				now := studioNowISO()
				m.mu.Lock()
				if t, ok := m.reverseTasks[cfg.TaskID]; ok && t.Status == "running" {
					if ev.Label != "" {
						t.StageLabel = ev.Label
					}
					if ev.Pct > 0 {
						t.ProgressPct = ev.Pct
					}
					t.UpdatedAt = now
				}
				m.mu.Unlock()
			}
			if cfg.RequestID != "" || cfg.TaskID != "" {
				m.broadcast(cfg.ProgressEvent, map[string]any{
					"taskId":    cfg.TaskID,
					"requestId": cfg.RequestID,
					"label":     ev.Label,
					"pct":       ev.Pct,
				})
			}
		case "lease_update":
			if ev.SessionName != "" {
				resultSession = ev.SessionName
				if ev.GPUType != "" {
					resultGPU = strings.ToUpper(ev.GPUType)
				}
				m.mu.Lock()
				slot.activeSess = ev.SessionName
				m.mu.Unlock()
				bgCtx := context.Background()
				existing, _ := m.store.GetLeaseBySession(bgCtx, ev.SessionName)
				lid := newStudioID("lease")
				started := studioNowISO()
				if existing != nil {
					lid = existing.ID
					if existing.StartedAt != "" {
						started = existing.StartedAt
					}
				} else if sameGPU, _ := m.store.GetActiveLeaseByGPU(bgCtx, resultGPU); sameGPU != nil && sameGPU.SessionName != ev.SessionName && strings.HasPrefix(sameGPU.SessionName, "studio-") {
					sameGPU.Status = leaseStatusStopped
					sameGPU.StoppedAt = studioNowISO()
					sameGPU.ExpiresAt = ""
					_ = m.store.UpsertLease(bgCtx, *sameGPU)
				}
				loadedFam := ev.LoadedFamily
				if loadedFam == "" {
					loadedFam = "vlm_reverse"
				}
				stVal := ev.Status
				if stVal == "" {
					stVal = leaseStatusBusy
				}
				_ = m.store.UpsertLease(bgCtx, StudioGPULease{
					ID:           lid,
					SessionName:  ev.SessionName,
					GPUType:      resultGPU,
					Status:       stVal,
					LoadedFamily: loadedFam,
					LoadedModels: ev.LoadedModels,
					StartedAt:    started,
					LastActiveAt: studioNowISO(),
				})
				m.invalidateGPUCache()
				m.broadcastGPUState(bgCtx)
			}
		case cfg.ResultEvent, "reverse_result", "enhance_result":
			if ev.Prompt != "" {
				resultPrompt = ev.Prompt
			}
			if ev.Model != "" {
				resultModel = ev.Model
			}
			if ev.GPUType != "" {
				resultGPU = strings.ToUpper(ev.GPUType)
			}
			if ev.SessionName != "" {
				resultSession = ev.SessionName
			}
			resultHotHit = ev.HotHit
		case "error":
			if ev.Message != "" {
				lastErrMsg = ev.Message
			}
		}
	})

	if (errors.Is(ctx.Err(), context.Canceled) || errors.Is(rCtx.Err(), context.DeadlineExceeded)) && resultSession != "" && strings.HasPrefix(resultSession, "studio-") {
		m.restartKernelBestEffort(resultSession)
	}

	// Restore idle lease countdown (unless another Colab generation job is already queued on this GPU slot).
	bgCtx := context.Background()
	hasMoreColab := len(slot.jobCh) > 0
	var curLease *StudioGPULease
	if resultSession != "" {
		curLease, _ = m.store.GetLeaseBySession(bgCtx, resultSession)
	}
	if curLease == nil {
		curLease, _ = m.store.GetActiveLeaseByGPU(bgCtx, resultGPU)
	}
	if curLease != nil && curLease.Status != leaseStatusStopped && strings.HasPrefix(curLease.SessionName, "studio-") {
		ttl := time.Duration(settings.LeaseTTLSec) * time.Second
		if ttl <= 0 {
			ttl = 10 * time.Minute
		}
		curLease.Status = leaseStatusReady
		if runErr == nil && lastErrMsg == "" {
			curLease.LoadedFamily = "vlm_reverse"
		}
		curLease.LastActiveAt = studioNowISO()
		if !hasMoreColab {
			curLease.ExpiresAt = time.Now().UTC().Add(ttl).Format(time.RFC3339Nano)
		} else {
			curLease.ExpiresAt = ""
		}
		_ = m.store.UpsertLease(bgCtx, *curLease)
		if !hasMoreColab {
			m.armLeaseTimer(curLease.GPUType, curLease.SessionName, ttl)
		}
		m.invalidateGPUCache()
		m.broadcastGPUState(bgCtx)
	} else if !hasMoreColab && resultSession != "" && strings.HasPrefix(resultSession, "studio-") {
		m.armLeaseTimer(resultGPU, resultSession, 10*time.Minute)
	}

	if runErr != nil || lastErrMsg != "" {
		msg := lastErrMsg
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		return StudioReversePromptResult{}, fmt.Errorf("%s: %s", cfg.ErrPrefix, msg)
	}
	if strings.TrimSpace(resultPrompt) == "" {
		return StudioReversePromptResult{}, errors.New(cfg.EmptyErr)
	}

	return StudioReversePromptResult{
		Prompt:       resultPrompt,
		ChannelID:    "colab_gpu",
		ChannelLabel: fmt.Sprintf("Colab %s 本地", resultGPU),
		Model:        resultModel,
		Style:        cfg.NormStyle,
		GPUType:      resultGPU,
		SessionName:  resultSession,
		HotHit:       resultHotHit,
	}, nil
}

func buildBailianExecEnv(ch StudioBailianChannel) []string {
	raw := os.Environ()
	filtered := make([]string, 0, len(raw)+4)
	stripProxy := ch.Kind == bailianKindSWAS || isLoopbackBaseURL(ch.BaseURL)
	for _, entry := range raw {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if k == "DASHSCOPE_API_KEY" || k == "DASHSCOPE_BASE_URL" {
			continue
		}
		if stripProxy {
			uk := strings.ToUpper(k)
			if uk == "ALL_PROXY" || uk == "HTTP_PROXY" || uk == "HTTPS_PROXY" {
				continue
			}
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered,
		"BAILIAN_CALLER_TYPE=script",
		"BAILIAN_CALLER_NAME=grock-gateway",
		"NO_COLOR=1",
	)
	if stripProxy {
		filtered = append(filtered, "NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost")
	}
	return filtered
}

func decodeBailianMessageContent(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return asStr
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var sb strings.Builder
		for _, p := range parts {
			if t := strings.TrimSpace(p.Text); t != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(t)
			}
		}
		return sb.String()
	}
	return ""
}

func cleanCopilotOutputText(s string) string {
	out := strings.TrimSpace(s)
	if out == "" {
		return ""
	}
	if strings.HasPrefix(out, "```") {
		lines := strings.Split(out, "\n")
		if len(lines) >= 2 {
			end := len(lines)
			if strings.TrimSpace(lines[end-1]) == "```" {
				end--
			}
			if end > 1 {
				out = strings.TrimSpace(strings.Join(lines[1:end], "\n"))
			}
		}
	}
	for _, pair := range [][2]string{{`"`, `"`}, {`“`, `”`}} {
		if len(out) > len(pair[0])+len(pair[1]) && strings.HasPrefix(out, pair[0]) && strings.HasSuffix(out, pair[1]) {
			inner := strings.TrimSpace(out[len(pair[0]) : len(out)-len(pair[1])])
			if inner != "" && !strings.Contains(inner, pair[0]) {
				out = inner
			}
		}
	}
	return out
}

func extractBailianChatText(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}
	type msgChoice struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	var obj struct {
		Content json.RawMessage `json:"content"`
		Choices []msgChoice     `json:"choices"`
		Output  struct {
			Text    string      `json:"text"`
			Choices []msgChoice `json:"choices"`
		} `json:"output"`
	}
	if json.Unmarshal([]byte(trimmed), &obj) == nil {
		if s := decodeBailianMessageContent(obj.Content); strings.TrimSpace(s) != "" {
			return cleanCopilotOutputText(s)
		}
		if len(obj.Choices) > 0 {
			if s := decodeBailianMessageContent(obj.Choices[0].Message.Content); strings.TrimSpace(s) != "" {
				return cleanCopilotOutputText(s)
			}
		}
		if len(obj.Output.Choices) > 0 {
			if s := decodeBailianMessageContent(obj.Output.Choices[0].Message.Content); strings.TrimSpace(s) != "" {
				return cleanCopilotOutputText(s)
			}
		}
		if strings.TrimSpace(obj.Output.Text) != "" {
			return cleanCopilotOutputText(obj.Output.Text)
		}
	}
	return cleanCopilotOutputText(trimmed)
}

func (m *studioManager) notifyIfIdle(title, body string) {
	if m.srv == nil || m.srv.notifier == nil {
		return
	}
	m.wsMu.Lock()
	activeClients := len(m.wsClients)
	m.wsMu.Unlock()
	if activeClients > 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = m.srv.notifier.Send(ctx, permission.Notification{
			Event:     "studio",
			SessionID: "studio",
			Title:     title,
			Body:      body,
			Timestamp: time.Now().UTC(),
		})
	}()
}

func (m *studioManager) broadcastGPUState(ctx context.Context) {
	snap := m.buildGPUStatusSnapshot(ctx)
	m.broadcast("gpu_state", map[string]any{
		"activeLease":  snap.ActiveLease,
		"activeLeases": snap.ActiveLeases,
		"checkedAt":    snap.CheckedAt,
	})
}

func (m *studioManager) broadcast(frameType string, payload any) {
	raw, err := json.Marshal(studioWSFrame{
		Type:    frameType,
		Payload: payload,
		Time:    time.Now().UnixMilli(),
	})
	if err != nil {
		return
	}
	m.wsMu.Lock()
	clients := make([]*studioWSConn, 0, len(m.wsClients))
	for c := range m.wsClients {
		clients = append(clients, c)
	}
	m.wsMu.Unlock()
	for _, c := range clients {
		c.enqueue(raw)
	}
}

func (m *studioManager) addWS(c *studioWSConn) {
	m.wsMu.Lock()
	m.wsClients[c] = struct{}{}
	m.wsMu.Unlock()
}

func (m *studioManager) removeWS(c *studioWSConn) {
	m.wsMu.Lock()
	delete(m.wsClients, c)
	m.wsMu.Unlock()
	c.close()
}

func (m *studioManager) closeAllWS() {
	m.wsMu.Lock()
	for c := range m.wsClients {
		c.close()
	}
	m.wsClients = make(map[*studioWSConn]struct{})
	m.wsMu.Unlock()
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func formatBytesHuman(n int64) string {
	const (
		kb = 1024
		mb = kb * 1024
		gb = mb * 1024
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
