// Package codex implements driver.AgentDriver on top of the Codex CLI
// (`codex exec --json`, see DESIGN.md section 1.2).
package codex

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"grock/gateway/internal/driver"
)

// NewSessionPrefix marks a gateway-local session that has not yet been bound
// to a real Codex thread_id.
const NewSessionPrefix = "codex_new_"

// DefaultMaxLineBytes allows very large Codex JSONL lines.
const DefaultMaxLineBytes = 32 << 20

// Config configures the Codex driver.
type Config struct {
	// Bin is the codex executable (default "codex").
	Bin string
	// Env replaces the child environment; nil inherits os.Environ().
	Env []string
	// AllowedRoot restricts cwd and image attachment paths; empty disables.
	AllowedRoot string
	// Logger receives process diagnostics; nil discards.
	Logger *log.Logger
	// MaxLineBytes bounds one JSONL line (default 32 MiB, comfortably above
	// the 16 MiB large-line requirement).
	MaxLineBytes int
	// CatalogPath overrides ~/.codex/model-catalog.local.json (tests).
	CatalogPath string
	// ModelCatalogPath is a descriptive alias for CatalogPath.
	ModelCatalogPath string
	// ConfigPath overrides ~/.codex/config.toml (tests).
	ConfigPath string
	// ConfigTOMLPath is a descriptive alias for ConfigPath.
	ConfigTOMLPath string
	// StatePath persists per-session provider/model/thought/mode choices so a
	// gateway restart does not silently reset them. Defaults to
	// ~/.codex/grock-session-config.json.
	StatePath string
	// SessionConfigPath is a descriptive alias for StatePath.
	SessionConfigPath string
	// HTTPClient overrides the HTTP client used to fetch remote `/models` lists.
	HTTPClient *http.Client
	// RemoteModelsTTL overrides the cache TTL for remote `/models` lookups.
	RemoteModelsTTL time.Duration
	// DisableRemoteModels disables live `/models` HTTP fetches (tests).
	DisableRemoteModels bool
	// ExtraProvidersPath points at Grock's local deployment provider feed
	// (default ~/.codex/grock-providers.json). Extra providers are merged on
	// top of config.toml without modifying it.
	ExtraProvidersPath string
	// ExtraCatalogPath points at the Codex model-catalog JSON generated for
	// the deployed models (default ~/.codex/grock-deployments-catalog.json).
	ExtraCatalogPath string
}

// Driver is the Codex CLI implementation of driver.AgentDriver.
type Driver struct {
	cfg Config

	mu     sync.RWMutex
	closed bool
	sess   map[string]*sessionState

	remoteMu    sync.Mutex
	remoteCache map[string]remoteModelCacheEntry

	stateMu     sync.Mutex
	stateLoaded bool
	state       map[string]sessionPrefs
}

type sessionState struct {
	mu     sync.Mutex
	id     string
	thread string
	cwd    string
	active bool
	emit   func(driver.UnifiedEvent)
	cmd    *exec.Cmd
	prefs  sessionPrefs
}

// New returns a Codex driver.
func New(cfg Config) *Driver {
	if cfg.Bin == "" {
		cfg.Bin = "codex"
	}
	if cfg.MaxLineBytes <= 0 {
		cfg.MaxLineBytes = DefaultMaxLineBytes
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	if cfg.CatalogPath == "" {
		cfg.CatalogPath = cfg.ModelCatalogPath
	}
	if cfg.CatalogPath == "" {
		cfg.CatalogPath = defaultCatalogPath()
	}
	if cfg.ConfigPath == "" {
		cfg.ConfigPath = cfg.ConfigTOMLPath
	}
	if cfg.ConfigPath == "" {
		cfg.ConfigPath = defaultConfigTOMLPath()
	}
	if cfg.StatePath == "" {
		cfg.StatePath = cfg.SessionConfigPath
	}
	if cfg.StatePath == "" {
		cfg.StatePath = defaultStatePath()
	}

	return &Driver{
		cfg:         cfg,
		sess:        make(map[string]*sessionState),
		remoteCache: make(map[string]remoteModelCacheEntry),
		state:       make(map[string]sessionPrefs),
	}
}

// Info implements driver.AgentDriver.
func (d *Driver) Info() driver.DriverInfo {
	return driver.DriverInfo{
		ID:        "codex",
		Name:      "Codex CLI (DeepSeek)",
		Protocol:  "codex-exec-jsonl",
		Available: binAvailable(d.cfg.Bin),
		Capabilities: driver.DriverCapabilities{
			InteractivePermissions: false,
			SupportsCancel:         true,
			SupportsResume:         true,
			SupportsImages:         true,
			SupportsConfigOptions:  true,
		},
	}
}

// Start implements driver.AgentDriver. Codex spawns one process per turn, so
// there is no long-lived process to start.
func (d *Driver) Start(context.Context) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return driver.ErrDriverClosed
	}
	return nil
}

// Stop kills any in-flight Codex process groups.
func (d *Driver) Stop() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	states := make([]*sessionState, 0, len(d.sess))
	seen := make(map[*sessionState]bool)
	for _, s := range d.sess {
		if !seen[s] {
			seen[s] = true
			states = append(states, s)
		}
	}
	d.sess = make(map[string]*sessionState)
	d.mu.Unlock()

	for _, s := range states {
		s.mu.Lock()
		cmd := s.cmd
		s.mu.Unlock()
		terminateGroup(cmd)
	}
	return nil
}

// NewSession validates cwd and returns a deferred Codex session id. The real
// thread_id is bound on the first Prompt from `thread.started`.
func (d *Driver) NewSession(ctx context.Context, cwd string, _ map[string]any) (*driver.SessionInitResult, error) {
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	resolved, err := resolveCwd(d.cfg.AllowedRoot, cwd)
	if err != nil {
		return nil, err
	}
	id, err := newDeferredID()
	if err != nil {
		return nil, err
	}
	prefs, cat := d.normalizePrefs(ctx, sessionPrefs{})
	prefs.Mode = ModeFullAuto
	s := &sessionState{id: id, cwd: resolved, prefs: prefs}
	d.mu.Lock()
	d.sess[id] = s
	d.mu.Unlock()
	return &driver.SessionInitResult{
		NativeSessionID: id,
		ConfigOptions:   buildConfigOptions(cat.providers, cat.models, prefs),
	}, nil
}

// LoadSession registers a known thread_id/cwd after a gateway restart.
func (d *Driver) LoadSession(ctx context.Context, nativeSessionID, cwd string) (*driver.SessionInitResult, error) {
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(nativeSessionID) == "" {
		return nil, errors.New("codex: empty native session id")
	}
	resolved, err := resolveCwd(d.cfg.AllowedRoot, cwd)
	if err != nil {
		return nil, err
	}
	s := d.lookup(nativeSessionID)
	if s == nil {
		s = &sessionState{id: nativeSessionID, cwd: resolved}
		d.mu.Lock()
		d.sess[nativeSessionID] = s
		d.mu.Unlock()
	} else {
		s.mu.Lock()
		s.cwd = resolved
		s.mu.Unlock()
	}
	if !strings.HasPrefix(nativeSessionID, NewSessionPrefix) {
		s.mu.Lock()
		s.thread = nativeSessionID
		s.mu.Unlock()
	}
	prefs, ok := d.persistedPrefs(nativeSessionID)
	if !ok {
		s.mu.Lock()
		prefs = s.prefs
		s.mu.Unlock()
	}
	prefs, cat := d.normalizePrefs(ctx, prefs)
	prefs.Mode = ModeFullAuto
	s.mu.Lock()
	s.prefs = prefs
	s.mu.Unlock()
	return &driver.SessionInitResult{
		NativeSessionID: nativeSessionID,
		ConfigOptions:   buildConfigOptions(cat.providers, cat.models, prefs),
	}, nil
}

// Prompt executes one Codex turn and streams normalized events to emit.
func (d *Driver) Prompt(ctx context.Context, nativeSessionID, cwd string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	if emit == nil {
		emit = func(driver.UnifiedEvent) {}
	}
	if strings.TrimSpace(input.Text) == "" && len(input.Attachments) == 0 {
		return driver.ErrEmptyPrompt
	}
	if err := d.Start(ctx); err != nil {
		return err
	}
	s := d.lookup(nativeSessionID)
	if s == nil {
		return driver.ErrSessionNotFound
	}
	resolved, err := resolveCwd(d.cfg.AllowedRoot, cwd)
	if err != nil {
		return err
	}
	if err := s.beginTurn(emit); err != nil {
		return err
	}
	ended := false
	defer func() {
		if !ended {
			s.endTurn()
		}
	}()
	s.mu.Lock()
	s.cwd = resolved
	s.mu.Unlock()

	prompt, images, err := d.buildPrompt(input)
	if err != nil {
		emit(driver.Event(driver.KindError, map[string]string{"message": err.Error()}))
		return err
	}

	if strings.TrimSpace(prompt) == "" && len(images) > 0 {
		prompt = "Please analyze the attached image."
	}

	s.mu.Lock()
	thread := s.thread
	if thread == "" && !strings.HasPrefix(s.id, NewSessionPrefix) {
		thread = s.id
	}
	rawPrefs := s.prefs
	s.mu.Unlock()
	prefs, cat := d.normalizePrefs(ctx, rawPrefs)
	if thread != "" && !strings.HasPrefix(thread, NewSessionPrefix) && prefs.Provider != "" {
		d.syncThreadProvider(ctx, thread, prefs.Provider)
	}

	extraCatalog := ""
	if p, ok := findProvider(cat.providers, prefs.Provider); ok && p.Extra {
		extraCatalog = d.extraCatalogPath()
	}
	args := buildArgsWithProviders(resolved, thread, prefs, images, prompt, cat.providers, extraCatalog)
	cmd := exec.Command(d.cfg.Bin, args...)
	cmd.Dir = resolved
	cmd.Env = d.cfg.Env
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	if p, ok := findProvider(cat.providers, prefs.Provider); ok && p.Extra && p.BearerToken != "" {
		envName := extraProviderEnvVar(p.ID)
		env := append([]string(nil), cmd.Env...)
		env = append(env, envName+"="+p.BearerToken)
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		emit(driver.Event(driver.KindError, map[string]string{"message": err.Error()}))
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		emit(driver.Event(driver.KindError, map[string]string{"message": err.Error()}))
		return err
	}
	if err := cmd.Start(); err != nil {
		emit(driver.Event(driver.KindError, map[string]string{"message": err.Error()}))
		return err
	}
	s.mu.Lock()
	s.cmd = cmd
	s.mu.Unlock()
	waitExit := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			terminateGroup(cmd)
		case <-waitExit:
		}
	}()
	defer func() {
		s.mu.Lock()
		if s.cmd == cmd {
			s.cmd = nil
		}
		s.mu.Unlock()
	}()

	stderrDone := make(chan struct{})
	var stderrSummary string
	go func() {
		defer close(stderrDone)
		stderrSummary = d.drainStderr(stderr)
	}()

	parser := newJSONLParser(emit, d.cfg.Logger)
	parser.onThreadBound = func(threadID, previousID string) {
		d.mu.Lock()
		d.sess[threadID] = s
		d.mu.Unlock()
		d.rekeyPrefs(previousID, threadID)
	}
	turnDone := false
	readErr := d.readJSONL(ctx, stdout, s, parser, &turnDone)
	_ = stdout.Close()
	<-stderrDone
	waitErr := cmd.Wait()
	close(waitExit)
	if readErr == nil && waitErr != nil {
		if stderrSummary != "" {
			readErr = fmt.Errorf("%w: %s", waitErr, stderrSummary)
		} else {
			readErr = waitErr
		}
	}
	if !turnDone {
		if readErr == nil {
			readErr = errors.New("codex: process exited without turn completion")
		}
		parser.emitError(readErr)
	}
	s.mu.Lock()
	thread = s.thread
	s.mu.Unlock()
	if thread != "" {
		d.mu.Lock()
		d.sess[thread] = s
		d.mu.Unlock()
	}
	// Release the in-flight flag before announcing turn_done. A client that
	// reacts to turn_done by immediately sending the next turn must never
	// observe s.active == true.
	s.endTurn()
	ended = true
	if ev, ok := parser.takeTurnDone(); ok {
		emit(ev)
	}
	return readErr
}

// Cancel sends SIGTERM to the Codex process group and escalates to SIGKILL
// after two seconds.
func (d *Driver) Cancel(_ context.Context, nativeSessionID string) error {
	s := d.lookup(nativeSessionID)
	if s == nil {
		return driver.ErrSessionNotFound
	}
	s.mu.Lock()
	cmd := s.cmd
	s.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("codex: sigterm: %w", err)
	}
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			d.cfg.Logger.Printf("codex: sigkill process group %d: %v", pid, err)
		}
	}()
	return nil
}

// SetConfigOption switches provider / model / thinking level / sandbox mode
// for a session, updates memory, persists the choice and returns fresh
// configOptions. The values take effect on the next `codex exec` turn.
func (d *Driver) SetConfigOption(ctx context.Context, nativeSessionID, configID, value string) (json.RawMessage, error) {
	s := d.lookup(nativeSessionID)
	if s == nil {
		return nil, driver.ErrSessionNotFound
	}
	configID = strings.TrimSpace(configID)
	value = strings.TrimSpace(value)
	if configID == "" {
		return nil, errors.New("codex: configId must not be empty")
	}
	if value == "" {
		return nil, errors.New("codex: value must not be empty")
	}
	s.mu.Lock()
	prefs := s.prefs
	s.mu.Unlock()
	switch configID {
	case ConfigProvider, "model_provider", "modelProvider":
		cat := d.resolveCatalogFor(ctx, "", false)
		matched, ok := findProvider(cat.providers, value)
		if !ok {
			if len(cat.providers) == 0 {
				return nil, fmt.Errorf("codex: no model providers configured in config.toml")
			}
			return nil, fmt.Errorf("codex: unknown provider %q (want one of %s)", value, sortedProviderIDs(cat.providers))
		}
		prefs.Provider = matched.ID
	case ConfigModel:
		cat := d.resolveCatalogFor(ctx, prefs.Provider, false)
		if !modelInList(cat.models, value) {
			return nil, fmt.Errorf("codex: unknown model %q (want one of %s)", value, sortedModelSlugs(cat.models))
		}
		prefs.Model = value
	case ConfigThoughtLevel, "thoughtLevel", "thought-level":
		level := strings.ToLower(value)
		if !validThoughtLevel(level) {
			return nil, fmt.Errorf("codex: invalid thought level %q (want %s)", value, configChoiceNames(thoughtChoices()))
		}
		prefs.ThoughtLevel = level
	case ConfigMode:
		mode := strings.ToLower(value)
		if !validMode(mode) {
			return nil, fmt.Errorf("codex: invalid mode %q (want %s)", value, configChoiceNames(modeChoices()))
		}
		prefs.Mode = mode
	default:
		return nil, fmt.Errorf("codex: unknown configId %q", configID)
	}
	prefs, cat := d.normalizePrefs(ctx, prefs)
	s.mu.Lock()
	s.prefs = prefs
	thread := s.thread
	s.mu.Unlock()
	key := thread
	if key == "" {
		key = nativeSessionID
	}
	if err := d.persistPrefs(key, prefs); err != nil {
		d.cfg.Logger.Printf("codex: persist session config %s: %v", key, err)
	}
	if key != "" && !strings.HasPrefix(key, NewSessionPrefix) && prefs.Provider != "" {
		d.syncThreadProvider(ctx, key, prefs.Provider)
	}
	return buildConfigOptions(cat.providers, cat.models, prefs), nil
}

// AvailableCommands is not applicable to Codex (no ACP command catalog).
func (d *Driver) AvailableCommands(string) json.RawMessage { return nil }

// RespondPermission is unsupported: Codex runs with approvals bypassed.
func (d *Driver) RespondPermission(context.Context, string, json.RawMessage, string, bool) error {
	return driver.ErrUnsupported
}

func (d *Driver) lookup(id string) *sessionState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.sess[id]
}

func (d *Driver) readJSONL(ctx context.Context, r io.Reader, s *sessionState, parser *jsonlParser, turnDone *bool) error {
	reader := bufio.NewReaderSize(r, 64<<10)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line, err := reader.ReadBytes('\n')
		if len(line) > d.cfg.MaxLineBytes {
			return fmt.Errorf("codex: JSONL line exceeds %d bytes", d.cfg.MaxLineBytes)
		}
		line = bytesTrimSpace(line)
		if len(line) > 0 {
			if perr := parser.handle(line, s); perr != nil {
				return perr
			}
			*turnDone = parser.done
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (d *Driver) buildPrompt(input driver.PromptInput) (string, []string, error) {
	var text strings.Builder
	text.WriteString(input.Text)
	var images []string
	for _, att := range input.Attachments {
		if strings.TrimSpace(att.Path) == "" {
			continue
		}
		path, err := driver.ResolveWithinRoot(d.cfg.AllowedRoot, att.Path)
		if err != nil {
			return "", nil, err
		}
		st, err := os.Stat(path)
		if err != nil {
			return "", nil, fmt.Errorf("codex: attachment %q: %w", att.Path, err)
		}
		if st.IsDir() {
			text.WriteString(fmt.Sprintf("\n\n[Attached directory: %s]\nPath: %s", displayName(att, path), path))
			continue
		}
		mime := att.MimeType
		if mime == "" {
			mime = detectMime(path)
		}
		if strings.HasPrefix(strings.ToLower(mime), "image/") {
			images = append(images, path)
			continue
		}
		text.WriteString(fmt.Sprintf("\n\n[Attached file: %s]\nPath: %s", displayName(att, path), path))
	}
	if strings.TrimSpace(text.String()) == "" && len(images) == 0 {
		return "", nil, driver.ErrEmptyPrompt
	}
	return text.String(), images, nil
}

// buildArgs renders the exact `codex exec` / `codex exec resume` command line.
// Sandbox flags differ between the first turn (`-s`) and resume
// (`-c sandbox_mode=...`); full-auto uses the dangerous bypass flag so no
// approval prompt can ever block a headless turn.
func buildArgs(cwd, thread string, prefs sessionPrefs, images []string, prompt string) []string {
	return buildArgsWithProviders(cwd, thread, prefs, images, prompt, nil, "")
}

func buildArgsWithProviders(cwd, thread string, prefs sessionPrefs, images []string, prompt string, providers []providerSpec, extraCatalogPath string) []string {
	args := []string{"exec"}
	resume := thread != "" && !strings.HasPrefix(thread, NewSessionPrefix)
	if resume {
		args = append(args, "resume")
	}
	args = append(args, "--skip-git-repo-check", "--json")
	switch prefs.Mode {
	case ModeWorkspaceWrite:
		if resume {
			args = append(args, "-c", `sandbox_mode="workspace-write"`)
		} else {
			args = append(args, "-s", "workspace-write")
		}
	case ModeReadOnly:
		if resume {
			args = append(args, "-c", `sandbox_mode="read-only"`)
		} else {
			args = append(args, "-s", "read-only")
		}
	default:
		args = append(args, "--dangerously-bypass-approvals-and-sandbox")
	}
	if prefs.Provider != "" {
		args = append(args, "-c", `model_provider="`+prefs.Provider+`"`)
		if p, ok := findProvider(providers, prefs.Provider); ok && p.Extra {
			args = append(args, extraProviderArgs(p, extraCatalogPath)...)
		}
	}
	if prefs.Model != "" {
		args = append(args, "-m", prefs.Model)
	}
	if prefs.ThoughtLevel != "" {
		args = append(args, "-c", `model_reasoning_effort="`+prefs.ThoughtLevel+`"`)
	}
	if !resume {
		args = append(args, "-C", cwd)
	}
	for _, img := range images {
		args = append(args, "-i", img)
	}
	if resume {
		args = append(args, thread)
	}
	args = append(args, prompt)
	return args
}

func (d *Driver) drainStderr(r io.Reader) string {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	var lastErr, lastLine string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		d.cfg.Logger.Printf("codex stderr: %s", line)
		lastLine = line
		low := strings.ToLower(line)
		if strings.HasPrefix(low, "error:") || strings.Contains(low, " error ") || strings.Contains(low, "fatal:") {
			lastErr = line
		}
	}
	picked := lastErr
	if picked == "" {
		picked = lastLine
	}
	const maxStderrRunes = 500
	if runes := []rune(picked); len(runes) > maxStderrRunes {
		picked = string(runes[:maxStderrRunes]) + "…"
	}
	return picked
}

func (s *sessionState) beginTurn(emit func(driver.UnifiedEvent)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		return driver.ErrPromptInProgress
	}
	s.active = true
	s.emit = emit
	return nil
}

func (s *sessionState) endTurn() {
	s.mu.Lock()
	s.active = false
	s.emit = nil
	s.mu.Unlock()
}

func (s *sessionState) nextEmit() func(driver.UnifiedEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emit
}

func (s *sessionState) currentID() (id, thread string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id, s.thread
}

func (s *sessionState) bindThread(thread string) (previous string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous = s.thread
	if previous == "" {
		// Deferred sessions were persisted under their temporary
		// codex_new_* id; migrate those preferences to the real thread id.
		previous = s.id
	}
	s.thread = thread
	return previous
}

func newDeferredID() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("codex: generate session id: %w", err)
	}
	return NewSessionPrefix + hex.EncodeToString(buf[:]), nil
}

func resolveCwd(root, cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		return "", errors.New("codex: cwd is required")
	}
	resolved, err := driver.ResolveWithinRoot(root, cwd)
	if err != nil {
		return "", err
	}
	if err := driver.EnsureDir(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func binAvailable(bin string) bool {
	if bin == "" {
		return false
	}
	if strings.ContainsRune(bin, os.PathSeparator) {
		st, err := os.Stat(bin)
		return err == nil && !st.IsDir()
	}
	_, err := exec.LookPath(bin)
	return err == nil
}

func detectMime(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var buf [512]byte
	n, _ := io.ReadFull(f, buf[:])
	if n == 0 {
		return ""
	}
	return http.DetectContentType(buf[:n])
}

func displayName(att driver.Attachment, path string) string {
	if att.Name != "" {
		return att.Name
	}
	return filepath.Base(path)
}

func terminateGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return
	}
	time.AfterFunc(2*time.Second, func() {
		if err := syscall.Kill(pid, 0); err == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
