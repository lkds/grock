// Package config defines the runtime configuration of the Grock gateway.
//
// Configuration sources are resolved in the following order (highest first):
//
//  1. command line flags
//  2. GROCK_* environment variables
//  3. built-in defaults
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Defaults used when neither a flag nor an environment variable is supplied.
const (
	DefaultAddr        = "0.0.0.0:8787"
	DefaultDataDir     = "/root/grock/data"
	DefaultAllowedRoot = "/root"
	DefaultAgyBin      = "agy"
	DefaultCodexBin    = "codex"
	DefaultQoderBin    = "qodercli"
	DefaultAPKPath     = "/root/grock/dist/grock-android.apk"
	// DefaultPermissionTimeout is the approval lifetime.
	DefaultPermissionTimeout = 10 * time.Minute
	// DefaultPermissionScanInterval is the expiry sweep cadence.
	DefaultPermissionScanInterval = 15 * time.Second
	// DefaultAgyIdleTimeout recycles an idle ACP child process (and its
	// per-session workers) to reclaim memory and pick up binary updates.
	DefaultAgyIdleTimeout = 2 * time.Hour
)

// Env var names understood by Load.
const (
	EnvAddr                   = "GROCK_ADDR"
	EnvDataDir                = "GROCK_DATA_DIR"
	EnvAllowedRoot            = "GROCK_ALLOWED_ROOT"
	EnvToken                  = "GROCK_TOKEN"
	EnvAgyBin                 = "GROCK_AGY_BIN"
	EnvAgySandbox             = "GROCK_AGY_SANDBOX"
	EnvAgyIdleTimeout         = "GROCK_AGY_IDLE_TIMEOUT"
	EnvCodexBin               = "GROCK_CODEX_BIN"
	EnvQoderBin               = "GROCK_QODER_BIN"
	EnvAPKPath                = "GROCK_APK_PATH"
	EnvWebDir                 = "GROCK_WEB_DIR"
	EnvPermissionTimeout      = "GROCK_PERMISSION_TIMEOUT"
	EnvPermissionScanInterval = "GROCK_PERMISSION_SCAN_INTERVAL"
)

// Config is the fully resolved gateway configuration.
type Config struct {
	// Addr is the HTTP listen address, e.g. "0.0.0.0:8787".
	Addr string
	// DataDir stores logs, uploads and (from M2 on) the SQLite database.
	DataDir string
	// AllowedRoot restricts session working directories and attachment paths.
	AllowedRoot string
	// Token enables the optional Bearer-token middleware. Empty means open.
	Token string
	// AgyBin is the executable used to spawn `agy acp`.
	AgyBin string
	// AgySandbox toggles the `--sandbox` flag passed to `agy acp`.
	AgySandbox bool
	// AgyIdleTimeout recycles idle ACP child processes after this duration.
	// Zero disables idle recycling.
	AgyIdleTimeout time.Duration
	// CodexBin is reserved for the M2 Codex driver.
	CodexBin string
	// QoderBin is the executable used to spawn `qodercli --acp`.
	QoderBin string
	// APKPath is served by /download/grock.apk in M3.
	APKPath string
	// WebDir optionally overrides the embedded PWA directory for live hot-reload.
	WebDir string
	// PermissionTimeout is how long pending approvals live before expiry.
	PermissionTimeout time.Duration
	// PermissionScanInterval is how often expired approvals are swept.
	PermissionScanInterval time.Duration
}

// Load resolves configuration from args (without the program name), the
// environment and built-in defaults. A nil or empty args slice is valid.
func Load(args []string) (*Config, error) {
	return LoadWith(args, os.Environ(), io.Discard)
}

// LoadWith is the testable form of Load. Environ must contain "KEY=VALUE"
// entries; usage receives flag parse errors and help output.
func LoadWith(args, environ []string, usage io.Writer) (*Config, error) {
	env := envMap(environ)

	cfg := &Config{
		Addr:        envString(env, EnvAddr, DefaultAddr),
		DataDir:     envString(env, EnvDataDir, DefaultDataDir),
		AllowedRoot: envString(env, EnvAllowedRoot, DefaultAllowedRoot),
		Token:       envString(env, EnvToken, ""),
		AgyBin:      envString(env, EnvAgyBin, DefaultAgyBin),
		CodexBin:    envString(env, EnvCodexBin, DefaultCodexBin),
		QoderBin:    envString(env, EnvQoderBin, DefaultQoderBin),
		APKPath:     envString(env, EnvAPKPath, DefaultAPKPath),
		WebDir:      envString(env, EnvWebDir, ""),
	}
	sandbox, err := envBool(env, EnvAgySandbox, false)
	if err != nil {
		return nil, err
	}
	cfg.AgySandbox = sandbox
	idleTimeout, err := envDurationAllowZero(env, EnvAgyIdleTimeout, DefaultAgyIdleTimeout)
	if err != nil {
		return nil, err
	}
	cfg.AgyIdleTimeout = idleTimeout
	timeout, err := envDuration(env, EnvPermissionTimeout, DefaultPermissionTimeout)
	if err != nil {
		return nil, err
	}
	scan, err := envDuration(env, EnvPermissionScanInterval, DefaultPermissionScanInterval)
	if err != nil {
		return nil, err
	}
	cfg.PermissionTimeout = timeout
	cfg.PermissionScanInterval = scan

	fs := flag.NewFlagSet("grock-gateway", flag.ContinueOnError)
	fs.SetOutput(usage)
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "runtime data directory (logs, uploads, database)")
	fs.StringVar(&cfg.AllowedRoot, "allowed-root", cfg.AllowedRoot, "root directory allowed for session cwd and attachments")
	fs.StringVar(&cfg.Token, "token", cfg.Token, "optional bearer token; empty disables authentication")
	fs.StringVar(&cfg.AgyBin, "agy-bin", cfg.AgyBin, "path to the agy executable")
	fs.BoolVar(&cfg.AgySandbox, "agy-sandbox", cfg.AgySandbox, "run agy acp with --sandbox")
	fs.DurationVar(&cfg.AgyIdleTimeout, "agy-idle-timeout", cfg.AgyIdleTimeout, "recycle idle ACP child processes after this duration (0 disables)")
	fs.StringVar(&cfg.CodexBin, "codex-bin", cfg.CodexBin, "path to the codex executable (reserved for M2)")
	fs.StringVar(&cfg.QoderBin, "qoder-bin", cfg.QoderBin, "path to the qodercli executable")
	fs.StringVar(&cfg.APKPath, "apk-path", cfg.APKPath, "Android APK served at /download/grock.apk")
	fs.StringVar(&cfg.WebDir, "web-dir", cfg.WebDir, "optional PWA asset directory overriding embedded UI for live hot-reload")
	fs.DurationVar(&cfg.PermissionTimeout, "permission-timeout", cfg.PermissionTimeout, "pending approval lifetime")
	fs.DurationVar(&cfg.PermissionScanInterval, "permission-scan-interval", cfg.PermissionScanInterval, "expired approval sweep interval")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("config: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate performs static sanity checks.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Addr) == "" {
		return errors.New("config: addr must not be empty")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("config: data-dir must not be empty")
	}
	if strings.TrimSpace(c.AllowedRoot) == "" {
		return errors.New("config: allowed-root must not be empty")
	}
	if !filepath.IsAbs(c.DataDir) {
		return fmt.Errorf("config: data-dir must be absolute, got %q", c.DataDir)
	}
	if !filepath.IsAbs(c.AllowedRoot) {
		return fmt.Errorf("config: allowed-root must be absolute, got %q", c.AllowedRoot)
	}
	if strings.TrimSpace(c.AgyBin) == "" {
		return errors.New("config: agy-bin must not be empty")
	}
	if strings.TrimSpace(c.QoderBin) == "" {
		return errors.New("config: qoder-bin must not be empty")
	}
	if c.PermissionTimeout <= 0 {
		return errors.New("config: permission-timeout must be positive")
	}
	if c.PermissionScanInterval <= 0 {
		return errors.New("config: permission-scan-interval must be positive")
	}
	if c.AgyIdleTimeout < 0 {
		return errors.New("config: agy-idle-timeout must not be negative")
	}
	return nil
}

// AgyLogPath returns the ACP protocol log file inside DataDir.
func (c *Config) AgyLogPath() string {
	return filepath.Join(c.DataDir, "agy-acp.log")
}

func envMap(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		m[key] = value
	}
	return m
}

func envString(env map[string]string, key, fallback string) string {
	if v, ok := env[key]; ok && strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func envDuration(env map[string]string, key string, fallback time.Duration) (time.Duration, error) {
	v, ok := env[key]
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("config: invalid duration for %s: %q", key, v)
	}
	return d, nil
}

func envDurationAllowZero(env map[string]string, key string, fallback time.Duration) (time.Duration, error) {
	v, ok := env[key]
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d < 0 {
		return 0, fmt.Errorf("config: invalid duration for %s: %q", key, v)
	}
	return d, nil
}

func envBool(env map[string]string, key string, fallback bool) (bool, error) {
	v, ok := env[key]
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return false, fmt.Errorf("config: invalid boolean for %s: %q", key, v)
	}
	return b, nil
}
