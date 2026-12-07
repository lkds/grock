// Package qoder implements driver.AgentDriver on top of the Qoder CLI
// `qodercli --acp` JSON-RPC server.
//
// Qoder speaks the same ACP transport as Antigravity, so this driver reuses
// the agy implementation while opting into Qoder's native modes (including
// `yolo`) and native `session/delete` support.
package qoder

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"grock/gateway/internal/driver/agy"
)

// DriverID is the stable identifier used by the gateway and web UI.
const DriverID = "qoder"

// DefaultBin is the executable name used when no explicit path is configured.
const DefaultBin = "qodercli"

// Config configures the Qoder driver.
type Config struct {
	// Bin is the qodercli executable. Empty defaults to "qodercli"; when the
	// name cannot be resolved, $HOME/.local/bin/qodercli is tried as well.
	Bin string
	// Env is the child environment; nil inherits os.Environ().
	Env []string
	// AllowedRoot restricts session cwd and attachment paths; empty disables.
	AllowedRoot string
	// MaxImageBytes bounds embedded images (default 15 MiB).
	MaxImageBytes int64
	// Logger receives ACP diagnostics; nil discards.
	Logger *log.Logger
	// ClientName/ClientVersion identify the gateway during initialize.
	ClientName    string
	ClientVersion string
	// IdleTimeout recycles the idle ACP process after inactivity. Zero disables.
	IdleTimeout time.Duration
}

// Driver is the Qoder ACP implementation of driver.AgentDriver. Embedding
// *agy.Driver makes it satisfy the optional lister/importer/command/deleter
// interfaces without duplicating the transport logic.
type Driver struct {
	*agy.Driver
}

// New constructs a Qoder driver. The ACP child is spawned lazily.
func New(cfg Config) *Driver {
	bin := ResolveBin(cfg.Bin)
	return &Driver{Driver: agy.New(agy.Config{
		ID:                    DriverID,
		Name:                  "Qoder CLI (qodercli --acp)",
		Bin:                   bin,
		Command:               []string{bin, "--acp"},
		NativeYOLO:            true,
		SupportsDeleteSession: true,
		Env:                   cfg.Env,
		AllowedRoot:           cfg.AllowedRoot,
		MaxImageBytes:         cfg.MaxImageBytes,
		Logger:                cfg.Logger,
		ClientName:            cfg.ClientName,
		ClientVersion:         cfg.ClientVersion,
		IdleTimeout:           cfg.IdleTimeout,
	})}
}

// ResolveBin validates an explicitly configured binary and otherwise falls
// back to $HOME/.local/bin/qodercli so systemd services with a minimal PATH
// still find Qoder.
func ResolveBin(bin string) string {
	configured := strings.TrimSpace(bin)
	if configured == "" {
		configured = DefaultBin
	}
	if strings.ContainsRune(configured, os.PathSeparator) {
		return configured
	}
	if resolved, err := exec.LookPath(configured); err == nil {
		return resolved
	}
	if configured == DefaultBin {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			fallback := filepath.Join(home, ".local", "bin", DefaultBin)
			if isExecutableFile(fallback) {
				return fallback
			}
		}
	}
	return configured
}

func isExecutableFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode()&0o111 != 0
}
