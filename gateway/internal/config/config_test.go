package config

import (
	"io"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	cfg, err := LoadWith(nil, nil, io.Discard)
	if err != nil {
		t.Fatalf("LoadWith() error = %v", err)
	}
	if cfg.Addr != DefaultAddr {
		t.Errorf("Addr = %q, want %q", cfg.Addr, DefaultAddr)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, DefaultDataDir)
	}
	if cfg.AllowedRoot != DefaultAllowedRoot {
		t.Errorf("AllowedRoot = %q, want %q", cfg.AllowedRoot, DefaultAllowedRoot)
	}
	if cfg.Token != "" {
		t.Errorf("Token = %q, want empty", cfg.Token)
	}
	if cfg.AgyBin != DefaultAgyBin || cfg.CodexBin != DefaultCodexBin || cfg.QoderBin != DefaultQoderBin {
		t.Errorf("bins = %q/%q/%q", cfg.AgyBin, cfg.CodexBin, cfg.QoderBin)
	}
	if cfg.AgySandbox {
		t.Error("AgySandbox = true, want false (sandbox is opt-in)")
	}
	if cfg.APKPath != DefaultAPKPath {
		t.Errorf("APKPath = %q, want %q", cfg.APKPath, DefaultAPKPath)
	}
	if got, want := cfg.AgyLogPath(), "/root/grock/data/agy-acp.log"; got != want {
		t.Errorf("AgyLogPath() = %q, want %q", got, want)
	}
	if cfg.PermissionTimeout != DefaultPermissionTimeout || cfg.PermissionScanInterval != DefaultPermissionScanInterval {
		t.Errorf("permission timing = %v/%v", cfg.PermissionTimeout, cfg.PermissionScanInterval)
	}
}

func TestFlagsOverrideEnvironment(t *testing.T) {
	env := []string{
		EnvAddr + "=127.0.0.1:9000",
		EnvToken + "=env-token",
		EnvAgySandbox + "=false",
		EnvDataDir + "=/tmp/env-data",
		EnvPermissionTimeout + "=2m",
	}
	cfg, err := LoadWith([]string{
		"--addr", "0.0.0.0:1234",
		"--token", "flag-token",
		"--agy-sandbox=true",
		"--data-dir", "/tmp/flag-data",
		"--allowed-root", "/tmp",
		"--permission-timeout", "45s",
		"--permission-scan-interval", "3s",
		"--qoder-bin", "/opt/qoder/qodercli",
	}, env, io.Discard)
	if err != nil {
		t.Fatalf("LoadWith() error = %v", err)
	}
	if cfg.Addr != "0.0.0.0:1234" {
		t.Errorf("Addr = %q", cfg.Addr)
	}
	if cfg.Token != "flag-token" {
		t.Errorf("Token = %q", cfg.Token)
	}
	if !cfg.AgySandbox {
		t.Error("AgySandbox = false, want flag value true")
	}
	if cfg.DataDir != "/tmp/flag-data" {
		t.Errorf("DataDir = %q", cfg.DataDir)
	}
	if cfg.AllowedRoot != "/tmp" {
		t.Errorf("AllowedRoot = %q", cfg.AllowedRoot)
	}
	if cfg.PermissionTimeout != 45*time.Second || cfg.PermissionScanInterval != 3*time.Second {
		t.Errorf("permission timing = %v/%v", cfg.PermissionTimeout, cfg.PermissionScanInterval)
	}
	if cfg.QoderBin != "/opt/qoder/qodercli" {
		t.Errorf("QoderBin = %q", cfg.QoderBin)
	}
}

func TestEnvironmentValues(t *testing.T) {
	env := []string{
		EnvAddr + "=1.2.3.4:8787",
		EnvToken + "=abc",
		EnvAllowedRoot + "=/srv",
		EnvAgyBin + "=/agy",
		EnvCodexBin + "=/bin/codex",
		EnvQoderBin + "=/opt/qoder/bin/qodercli",
		EnvAPKPath + "=/tmp/app.apk",
	}
	cfg, err := LoadWith(nil, env, io.Discard)
	if err != nil {
		t.Fatalf("LoadWith() error = %v", err)
	}
	if cfg.Addr != "1.2.3.4:8787" || cfg.Token != "abc" || cfg.AllowedRoot != "/srv" {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if cfg.AgyBin != "/agy" || cfg.CodexBin != "/bin/codex" || cfg.QoderBin != "/opt/qoder/bin/qodercli" || cfg.APKPath != "/tmp/app.apk" {
		t.Errorf("unexpected bins: %+v", cfg)
	}
}

func TestEmptyEnvironmentFallsBackToDefault(t *testing.T) {
	cfg, err := LoadWith(nil, []string{EnvAddr + "=", EnvToken + "="}, io.Discard)
	if err != nil {
		t.Fatalf("LoadWith() error = %v", err)
	}
	if cfg.Addr != DefaultAddr || cfg.Token != "" {
		t.Errorf("unexpected config: %+v", cfg)
	}
}

func TestInvalidValues(t *testing.T) {
	cases := [][]string{
		{"--agy-sandbox=notabool"},
		{"--data-dir", "relative/path"},
		{"--allowed-root", "relative"},
		{"--addr", ""},
		{"--unknown-flag"},
		{"positional"},
		{"--permission-timeout", "0s"},
		{"--permission-scan-interval", "-1s"},
	}
	for _, args := range cases {
		if _, err := LoadWith(args, nil, io.Discard); err == nil {
			t.Errorf("LoadWith(%q) expected error", args)
		}
	}
}

func TestInvalidSandboxEnv(t *testing.T) {
	_, err := LoadWith(nil, []string{EnvAgySandbox + "=maybe"}, io.Discard)
	if err == nil {
		t.Fatal("expected error for invalid boolean env")
	}
}
