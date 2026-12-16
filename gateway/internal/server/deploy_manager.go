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
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	deployPortBase         = 18000
	deployPortRange        = 20
	deployTunnelRemotePort = 8000
	deployBootstrapTimeout = 45 * time.Minute
	deployProbeTimeout     = 5 * time.Second
	deployReadyWait        = 60 * time.Second
)

// deployManager owns the lifecycle of local open-source model deployments on
// Colab GPUs: bootstrap on the VM, local SSH port-forward tunnel, health
// probes, and syncing ready deployments into the Codex driver's provider feed.
type deployManager struct {
	srv        *Server
	store      *studioStore
	dataDir    string
	runnerPath string
	codexHome  string

	mu       sync.Mutex
	runtimes map[string]*deployRuntime
	closed   bool
	bgCancel context.CancelFunc
	bgOnce   sync.Once
	wg       sync.WaitGroup

	// Test seams (nil uses production defaults).
	runRunner      func(ctx context.Context, args []string, onLine func(string)) error
	runTunnel      func(ctx context.Context, dep ModelDeployment, logPath string) error
	probe          func(ctx context.Context, baseURL string) error
	sessionExists  func(ctx context.Context, sessionName string) (bool, error)
	healthInterval time.Duration
}

type deployRuntime struct {
	mu          sync.Mutex
	cancel      context.CancelFunc
	done        chan struct{}
	stopping    bool
	healthFails int
}

func (r *deployRuntime) addHealthFail() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.healthFails++
	return r.healthFails
}

func (r *deployRuntime) resetHealthFails() {
	r.mu.Lock()
	r.healthFails = 0
	r.mu.Unlock()
}

func (r *deployRuntime) isStopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopping
}

func newDeployManager(srv *Server) *deployManager {
	dataDir := strings.TrimSpace(srv.cfg.DataDir)
	if dataDir == "" && srv.studio != nil {
		dataDir = srv.studio.dataDir
	}
	runnerPath := strings.TrimSpace(os.Getenv("GROCK_LLM_RUNNER"))
	if runnerPath == "" {
		if exe, err := os.Executable(); err == nil {
			cand := filepath.Join(filepath.Dir(exe), "..", "scripts", "llm_runner.py")
			if _, err := os.Stat(cand); err == nil {
				runnerPath = cand
			}
		}
	}
	if runnerPath == "" {
		if wd, err := os.Getwd(); err == nil {
			for _, rel := range []string{
				filepath.Join(wd, "scripts", "llm_runner.py"),
				filepath.Join(wd, "..", "scripts", "llm_runner.py"),
			} {
				if _, err := os.Stat(rel); err == nil {
					runnerPath = rel
					break
				}
			}
		}
	}
	if runnerPath == "" {
		runnerPath = "/root/grock/scripts/llm_runner.py"
	}
	return &deployManager{
		srv:        srv,
		store:      srv.studio.store,
		dataDir:    dataDir,
		runnerPath: runnerPath,
		codexHome:  grockCodexHomeDir(),
		runtimes:   make(map[string]*deployRuntime),
	}
}

func grockCodexHomeDir() string {
	if home := strings.TrimSpace(os.Getenv("CODEX_HOME")); home != "" {
		return home
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".codex")
	}
	return "/root/.codex"
}

func newDeployID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

func (m *deployManager) deployDir(id string) string {
	return filepath.Join(m.dataDir, "deployments", id)
}

func (m *deployManager) runRunnerDefault(ctx context.Context, args []string, onLine func(string)) error {
	full := append([]string{m.runnerPath}, args...)
	cmd := exec.CommandContext(ctx, "python3", full...)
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
		return fmt.Errorf("start llm_runner.py: %w", err)
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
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

func (m *deployManager) execRunner(ctx context.Context, args []string, onLine func(string)) error {
	if m.runRunner != nil {
		return m.runRunner(ctx, args, onLine)
	}
	return m.runRunnerDefault(ctx, args, onLine)
}

func (m *deployManager) probeDefault(ctx context.Context, baseURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: deployProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("probe status %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256*1024))
	return nil
}

func (m *deployManager) runProbe(ctx context.Context, baseURL string) error {
	if m.probe != nil {
		return m.probe(ctx, baseURL)
	}
	return m.probeDefault(ctx, baseURL)
}

func sshIdentityPath() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		home = "/root"
	}
	for _, name := range []string{"id_ed25519", "id_ecdsa"} {
		p := filepath.Join(home, ".ssh", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// runTunnelDefault runs `ssh -N -L ...` via `colab ssh --proxy-mode` until the
// context is cancelled or the tunnel process exits.
func (m *deployManager) runTunnelDefault(ctx context.Context, dep ModelDeployment, logPath string) error {
	args := []string{
		"-N",
		"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", dep.LocalPort, deployTunnelRemotePort),
		"-o", "ProxyCommand=colab --auth adc ssh --proxy-mode -s " + dep.SessionName,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	}
	if id := sshIdentityPath(); id != "" {
		args = append(args, "-i", id)
	}
	args = append(args, "root@colab-runtime")

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Env = stripProxyFromEnv(os.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second
	if logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			defer f.Close()
			fmt.Fprintf(f, "[tunnel] starting ssh local forward 127.0.0.1:%d -> colab:%d session=%s\n",
				dep.LocalPort, deployTunnelRemotePort, dep.SessionName)
			cmd.Stdout = f
			cmd.Stderr = f
		}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Wait()
}

func (m *deployManager) execTunnel(ctx context.Context, dep ModelDeployment, logPath string) error {
	if m.runTunnel != nil {
		return m.runTunnel(ctx, dep, logPath)
	}
	return m.runTunnelDefault(ctx, dep, logPath)
}

func (m *deployManager) sessionExistsDefault(ctx context.Context, sessionName string) (bool, error) {
	var exists bool
	var found bool
	err := m.execRunner(ctx, []string{"status", "--session", sessionName}, func(line string) {
		var ev struct {
			Event  string `json:"event"`
			Exists bool   `json:"exists"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "status" {
			exists = ev.Exists
			found = true
		}
	})
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	return exists, nil
}

func (m *deployManager) checkSessionExists(ctx context.Context, sessionName string) (bool, error) {
	if m.sessionExists != nil {
		return m.sessionExists(ctx, sessionName)
	}
	return m.sessionExistsDefault(ctx, sessionName)
}

func (m *deployManager) StartBackground() {
	m.bgOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		m.mu.Lock()
		m.bgCancel = cancel
		m.mu.Unlock()
		m.reconcile(ctx)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.healthLoop(ctx)
		}()
	})
}

func (m *deployManager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	cancel := m.bgCancel
	runtimes := make([]*deployRuntime, 0, len(m.runtimes))
	for _, rt := range m.runtimes {
		runtimes = append(runtimes, rt)
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, rt := range runtimes {
		rt.mu.Lock()
		rt.stopping = true
		rt.mu.Unlock()
		rt.cancel()
	}
	m.wg.Wait()
}

func (m *deployManager) reconcile(ctx context.Context) {
	_, _ = m.store.MarkInterruptedDeploymentsFailed(ctx, "gateway 重启，部署过程中断，请重新部署")
	deps, err := m.store.ListDeployments(ctx, 100)
	if err != nil {
		return
	}
	for _, dep := range deps {
		if dep.Status != deployStatusReady && dep.Status != deployStatusDegraded {
			continue
		}
		exists, serr := m.checkSessionExists(ctx, dep.SessionName)
		if serr == nil && !exists {
			_, _ = m.store.UpdateDeployment(ctx, dep.ID, func(d *ModelDeployment) error {
				d.Status = deployStatusFailed
				d.StageLabel = "Colab 运行时已结束"
				d.Error = "Colab 会话已失效（运行时已回收或超时），请重新部署"
				if d.StoppedAt == "" {
					d.StoppedAt = studioNowISO()
				}
				return nil
			})
			continue
		}
		m.startAttach(ctx, dep)
	}
	m.syncCodexProviders(ctx)
}

func (m *deployManager) startAttach(parent context.Context, dep ModelDeployment) {
	ctx, cancel := context.WithCancel(parent)
	rt := &deployRuntime{cancel: cancel, done: make(chan struct{})}
	m.registerRuntime(dep.ID, rt)
	go func() {
		defer close(rt.done)
		defer m.unregisterRuntime(dep.ID, rt)
		defer cancel()
		m.tunnelSupervisor(ctx, dep.ID)
		m.waitReady(ctx, dep.ID)
	}()
}

func (m *deployManager) registerRuntime(id string, rt *deployRuntime) {
	m.mu.Lock()
	m.runtimes[id] = rt
	m.mu.Unlock()
}

func (m *deployManager) getRuntime(id string) *deployRuntime {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runtimes[id]
}

func (m *deployManager) unregisterRuntime(id string, rt *deployRuntime) {
	m.mu.Lock()
	if m.runtimes[id] == rt {
		delete(m.runtimes, id)
	}
	m.mu.Unlock()
}

func (m *deployManager) tunnelSupervisor(ctx context.Context, id string) {
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		dep, err := m.store.GetDeployment(context.Background(), id)
		if err != nil {
			return
		}
		started := time.Now()
		terr := m.execTunnel(ctx, dep, dep.LogPath)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 30*time.Second {
			backoff = 2 * time.Second
		}
		_, _ = m.store.UpdateDeployment(context.Background(), id, func(d *ModelDeployment) error {
			if d.Status == deployStatusReady || d.Status == deployStatusConnecting {
				d.Status = deployStatusDegraded
				d.StageLabel = "本机转发隧道断开，正在自动重连…"
			}
			if terr != nil && d.Error == "" {
				d.Error = "隧道退出: " + terr.Error()
			}
			return nil
		})
		m.broadcastDeployment(id)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 10*time.Second {
			backoff += 2 * time.Second
		}
	}
}

// waitReady polls the local forwarded endpoint until the model server answers.
func (m *deployManager) waitReady(ctx context.Context, id string) bool {
	deadline := time.Now().Add(deployReadyWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		dep, err := m.store.GetDeployment(ctx, id)
		if err != nil {
			return false
		}
		if err := m.runProbe(ctx, dep.LocalBaseURL()); err == nil {
			rt := m.getRuntime(id)
			if rt != nil {
				rt.resetHealthFails()
			}
			_, uerr := m.store.UpdateDeployment(context.Background(), id, func(d *ModelDeployment) error {
				if d.Status == deployStatusStopped || d.Status == deployStatusStopping || d.Status == deployStatusFailed {
					return nil
				}
				now := studioNowISO()
				d.Status = deployStatusReady
				d.StageLabel = "服务就绪"
				d.ProgressPct = 100
				d.Error = ""
				d.LastHealthAt = now
				if d.ReadyAt == "" {
					d.ReadyAt = now
				}
				return nil
			})
			if uerr == nil {
				m.syncCodexProviders(context.Background())
				m.broadcastDeployment(id)
				return true
			}
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	_, _ = m.store.UpdateDeployment(context.Background(), id, func(d *ModelDeployment) error {
		if d.Status == deployStatusConnecting {
			d.Status = deployStatusDegraded
			d.StageLabel = "转发未就绪，后台继续重试…"
		}
		return nil
	})
	m.broadcastDeployment(id)
	return false
}

func (m *deployManager) allocatePort(ctx context.Context) (int, error) {
	deps, _ := m.store.ListDeployments(ctx, 200)
	used := make(map[int]bool)
	for _, d := range deps {
		if deployStatusActive(d.Status) && d.LocalPort > 0 {
			used[d.LocalPort] = true
		}
	}
	for port := deployPortBase; port < deployPortBase+deployPortRange; port++ {
		if used[port] {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		_ = ln.Close()
		return port, nil
	}
	return 0, &studioConflictError{Payload: map[string]any{
		"error": fmt.Sprintf("本机部署端口已用尽 (%d-%d)", deployPortBase, deployPortBase+deployPortRange-1),
	}}
}

type deployCreateRequest struct {
	Name     string `json:"name"`
	PresetID string `json:"presetId"`
	GPUType  string `json:"gpuType"`
}

// Create validates the request, records a queued deployment and launches the
// bootstrap worker in the background.
func (m *deployManager) Create(ctx context.Context, req deployCreateRequest) (ModelDeployment, error) {
	preset, gpuID, err := validateDeployRequest(req.PresetID, req.GPUType)
	if err != nil {
		return ModelDeployment{}, err
	}
	port, err := m.allocatePort(ctx)
	if err != nil {
		return ModelDeployment{}, err
	}
	id := "dep_" + newDeployID()
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = preset.Name
	}
	dep := ModelDeployment{
		ID:          id,
		Name:        name,
		PresetID:    preset.ID,
		ModelID:     preset.ModelID,
		HFRepo:      preset.HFRepo,
		GPUType:     gpuID,
		SessionName: "studio-llm-" + strings.TrimPrefix(id, "dep_"),
		LocalPort:   port,
		ProviderID:  "colab_" + id,
		Status:      deployStatusQueued,
		StageLabel:  "已加入部署队列",
		CreatedAt:   studioNowISO(),
	}
	if err := m.store.CreateDeployment(ctx, dep); err != nil {
		return ModelDeployment{}, err
	}
	m.broadcastDeployment(id)

	rtCtx, cancel := context.WithCancel(context.Background())
	rt := &deployRuntime{cancel: cancel, done: make(chan struct{})}
	m.registerRuntime(id, rt)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(rt.done)
		defer m.unregisterRuntime(id, rt)
		m.runDeploy(rtCtx, dep)
	}()
	return dep, nil
}

func (m *deployManager) updateDeployment(id string, fn func(*ModelDeployment) error) (ModelDeployment, error) {
	dep, err := m.store.UpdateDeployment(context.Background(), id, fn)
	if err == nil {
		m.broadcastDeployment(id)
	}
	return dep, err
}

// buildDeploySpec translates a deployment + preset into the JSON spec consumed
// by scripts/llm_runner.py (vLLM or llama.cpp engine).
func buildDeploySpec(dep ModelDeployment, preset DeployPreset) (map[string]any, error) {
	ctxLen := presetContextLen(preset, dep.GPUType)
	if ctxLen <= 0 {
		ctxLen = 32768
	}
	switch presetEngine(preset) {
	case "llama_cpp":
		if strings.TrimSpace(preset.GGUFRepo) == "" || len(preset.GGUFFiles) == 0 {
			return nil, fmt.Errorf("preset %s: llama_cpp requires ggufRepo and ggufFiles", preset.ID)
		}
		return map[string]any{
			"engine":           "llama_cpp",
			"session_name":     dep.SessionName,
			"gpu_type":         dep.GPUType,
			"model_id":         dep.ModelID,
			"gguf_repo":        preset.GGUFRepo,
			"gguf_files":       preset.GGUFFiles,
			"gguf_sizes":       preset.GGUFSizes,
			"mmproj_file":      preset.MMProjFile,
			"mmproj_size":      preset.MMProjSize,
			"llama_extra_args": preset.LlamaExtraArgs,
			"max_model_len":    ctxLen,
			"port":             deployTunnelRemotePort,
		}, nil
	default:
		return map[string]any{
			"engine":                 "vllm",
			"session_name":           dep.SessionName,
			"gpu_type":               dep.GPUType,
			"hf_repo":                dep.HFRepo,
			"served_model_name":      dep.ModelID,
			"max_model_len":          ctxLen,
			"dtype":                  dtypeForDeployGPU(dep.GPUType),
			"port":                   deployTunnelRemotePort,
			"tool_call_parser":       preset.ToolCallParser,
			"reasoning_parser":       preset.ReasoningParser,
			"trust_remote_code":      preset.TrustRemoteCode,
			"gpu_memory_utilization": 0.90,
		}, nil
	}
}

func (m *deployManager) runDeploy(ctx context.Context, dep ModelDeployment) {
	dir := m.deployDir(dep.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.failDeployment(dep.ID, "创建部署目录失败: "+err.Error())
		return
	}
	specPath := filepath.Join(dir, "spec.json")
	logPath := filepath.Join(dir, "deploy.log")
	preset, _ := findDeployPreset(dep.PresetID)

	spec, serr := buildDeploySpec(dep, preset)
	if serr != nil {
		m.failDeployment(dep.ID, serr.Error())
		return
	}
	specRaw, _ := json.MarshalIndent(spec, "", "  ")
	if err := os.WriteFile(specPath, specRaw, 0o644); err != nil {
		m.failDeployment(dep.ID, "写入部署 spec 失败: "+err.Error())
		return
	}
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	appendLog := func(line string) {
		if logFile != nil {
			_, _ = logFile.WriteString(line + "\n")
		}
	}
	defer func() {
		if logFile != nil {
			_ = logFile.Close()
		}
	}()

	m.updateDeployment(dep.ID, func(d *ModelDeployment) error {
		d.LogPath = logPath
		d.StartedAt = studioNowISO()
		d.Status = deployStatusStartingGPU
		d.StageLabel = "准备启动 Colab GPU…"
		d.ProgressPct = 5
		return nil
	})

	bootCtx, cancelBoot := context.WithTimeout(ctx, deployBootstrapTimeout)
	defer cancelBoot()
	var runnerErr error
	runErr := m.execRunner(bootCtx, []string{"bootstrap", "--spec", specPath}, func(line string) {
		appendLog(line)
		var ev struct {
			Event  string `json:"event"`
			Status string `json:"status"`
			Label  string `json:"label"`
			Pct    int    `json:"pct"`
			Error  string `json:"error"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			return
		}
		switch ev.Event {
		case "stage":
			_, _ = m.store.UpdateDeployment(context.Background(), dep.ID, func(d *ModelDeployment) error {
				if d.Status == deployStatusStopping || d.Status == deployStatusStopped {
					return nil
				}
				if ev.Status != "" {
					d.Status = ev.Status
				}
				if ev.Label != "" {
					d.StageLabel = ev.Label
				}
				if ev.Pct > 0 {
					d.ProgressPct = ev.Pct
				}
				return nil
			})
			m.broadcastDeployment(dep.ID)
		case "error":
			runnerErr = errors.New(ev.Error)
		}
	})
	if ctx.Err() != nil {
		return
	}
	if runErr != nil || runnerErr != nil {
		msg := ""
		if runnerErr != nil {
			msg = runnerErr.Error()
		} else {
			msg = runErr.Error()
		}
		m.failDeployment(dep.ID, msg)
		m.stopColabSession(dep.SessionName)
		return
	}

	m.updateDeployment(dep.ID, func(d *ModelDeployment) error {
		d.Status = deployStatusConnecting
		d.StageLabel = "建立本机转发隧道…"
		d.ProgressPct = 92
		return nil
	})

	tunCtx, tunCancel := context.WithCancel(ctx)
	defer tunCancel()
	go m.tunnelSupervisor(tunCtx, dep.ID)
	if m.waitReady(ctx, dep.ID) {
		m.updateDeployment(dep.ID, func(d *ModelDeployment) error {
			d.StageLabel = "服务就绪"
			return nil
		})
		m.syncCodexProviders(context.Background())
	}
	<-ctx.Done()
}

func (m *deployManager) failDeployment(id, msg string) {
	_, _ = m.store.UpdateDeployment(context.Background(), id, func(d *ModelDeployment) error {
		if d.Status == deployStatusStopping || d.Status == deployStatusStopped {
			return nil
		}
		d.Status = deployStatusFailed
		d.StageLabel = "部署失败"
		d.Error = msg
		if d.StoppedAt == "" {
			d.StoppedAt = studioNowISO()
		}
		return nil
	})
	m.syncCodexProviders(context.Background())
	m.broadcastDeployment(id)
}

func (m *deployManager) stopColabSession(sessionName string) {
	if !strings.HasPrefix(sessionName, "studio-llm-") {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_ = m.execRunner(ctx, []string{"stop", "--session", sessionName}, nil)
}

// Stop cancels the deployment worker, tears down the tunnel and releases the
// Colab GPU session.
func (m *deployManager) Stop(ctx context.Context, id string) (ModelDeployment, error) {
	dep, err := m.store.GetDeployment(ctx, id)
	if err != nil {
		return ModelDeployment{}, err
	}
	if dep.Status == deployStatusStopped || dep.Status == deployStatusFailed {
		return dep, nil
	}
	_, _ = m.store.UpdateDeployment(ctx, id, func(d *ModelDeployment) error {
		d.Status = deployStatusStopping
		d.StageLabel = "正在停止并释放 Colab GPU…"
		return nil
	})
	m.broadcastDeployment(id)

	if rt := m.getRuntime(id); rt != nil {
		rt.mu.Lock()
		rt.stopping = true
		rt.mu.Unlock()
		rt.cancel()
		select {
		case <-rt.done:
		case <-time.After(10 * time.Second):
		}
	}
	m.stopColabSession(dep.SessionName)

	updated, uerr := m.store.UpdateDeployment(ctx, id, func(d *ModelDeployment) error {
		d.Status = deployStatusStopped
		d.StageLabel = "已停止"
		d.ProgressPct = 0
		d.StoppedAt = studioNowISO()
		return nil
	})
	if uerr != nil {
		return ModelDeployment{}, uerr
	}
	m.syncCodexProviders(ctx)
	m.broadcastDeployment(id)
	return updated, nil
}

func (m *deployManager) List(ctx context.Context) []ModelDeployment {
	deps, err := m.store.ListDeployments(ctx, 50)
	if err != nil || deps == nil {
		return []ModelDeployment{}
	}
	return deps
}

func (m *deployManager) Get(ctx context.Context, id string) (ModelDeployment, error) {
	return m.store.GetDeployment(ctx, id)
}

// ReadLogs returns the tail of a deployment's log file (bounded to ~64 KiB).
func (m *deployManager) ReadLogs(ctx context.Context, id string) (string, error) {
	dep, err := m.store.GetDeployment(ctx, id)
	if err != nil {
		return "", err
	}
	if dep.LogPath == "" {
		return "", nil
	}
	f, err := os.Open(dep.LogPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	const maxBytes = 64 * 1024
	if st.Size() > maxBytes {
		_, _ = f.Seek(st.Size()-maxBytes, io.SeekStart)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > 300 {
		lines = lines[len(lines)-300:]
	}
	return strings.Join(lines, "\n"), nil
}

func (m *deployManager) healthLoop(ctx context.Context) {
	interval := m.healthInterval
	if interval <= 0 {
		interval = 20 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.checkHealth(ctx)
		}
	}
}

func (m *deployManager) checkHealth(ctx context.Context) {
	deps, err := m.store.ListDeployments(ctx, 100)
	if err != nil {
		return
	}
	for _, dep := range deps {
		if dep.Status != deployStatusReady && dep.Status != deployStatusDegraded {
			continue
		}
		rt := m.getRuntime(dep.ID)
		pctx, cancel := context.WithTimeout(ctx, deployProbeTimeout)
		perr := m.runProbe(pctx, dep.LocalBaseURL())
		cancel()
		if perr == nil {
			if rt != nil {
				rt.resetHealthFails()
			}
			updated, uerr := m.store.UpdateDeployment(ctx, dep.ID, func(d *ModelDeployment) error {
				d.LastHealthAt = studioNowISO()
				if d.Status == deployStatusDegraded {
					d.Status = deployStatusReady
					d.StageLabel = "服务就绪"
					d.ProgressPct = 100
					d.Error = ""
				}
				return nil
			})
			if uerr == nil && dep.Status != deployStatusReady {
				m.syncCodexProviders(ctx)
				m.broadcastDeployment(dep.ID)
				_ = updated
			}
			continue
		}
		if rt == nil {
			continue
		}
		fails := rt.addHealthFail()
		if fails >= 2 && dep.Status == deployStatusReady {
			_, uerr := m.store.UpdateDeployment(ctx, dep.ID, func(d *ModelDeployment) error {
				if d.Status == deployStatusReady {
					d.Status = deployStatusDegraded
					d.StageLabel = "健康检查失败，等待隧道恢复…"
				}
				return nil
			})
			if uerr == nil {
				m.broadcastDeployment(dep.ID)
			}
		}
	}
}

func (m *deployManager) broadcastDeployment(id string) {
	if m.srv == nil || m.srv.studio == nil {
		return
	}
	dep, err := m.store.GetDeployment(context.Background(), id)
	if err != nil {
		return
	}
	m.srv.studio.broadcast("deployment_update", dep)
}
