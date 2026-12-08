package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:8765" {
		t.Fatalf("unexpected listen addr: %s", cfg.ListenAddr)
	}
	if !filepath.IsAbs(cfg.DataDir) {
		t.Fatalf("data dir should be absolute, got %s", cfg.DataDir)
	}
	if !filepath.IsAbs(cfg.DatabasePath) {
		t.Fatalf("database path should be absolute, got %s", cfg.DatabasePath)
	}
}

func TestLoadRejectsNonLoopbackWithoutOptIn(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.json")
	content := `{"listen_addr":"0.0.0.0:8765"}`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if _, err := Load(configPath); err == nil {
		t.Fatal("expected error for non-loopback address without opt-in")
	}
}

func TestLoadAllowsNonLoopbackWithOptIn(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.json")
	content := `{"listen_addr":"0.0.0.0:8765","allow_non_loopback":true}`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if _, err := Load(configPath); err != nil {
		t.Fatalf("expected opt-in to be accepted: %v", err)
	}
}

func TestAllowedRootsAreNormalized(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.json")
	rawRoot := filepath.Join(t.TempDir(), "projects")
	content := `{"allowed_roots":["` + filepath.ToSlash(rawRoot) + `"]}`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.AllowedRoots) != 1 {
		t.Fatalf("expected 1 root, got %d", len(cfg.AllowedRoots))
	}
	if filepath.Separator == '\\' && filepath.VolumeName(cfg.AllowedRoots[0]) == "" {
		t.Fatalf("expected absolute root, got %s", cfg.AllowedRoots[0])
	}
	if runtime.GOOS == "windows" && cfg.AllowedRoots[0][len(cfg.AllowedRoots[0])-1] == '/' {
		t.Fatalf("expected no trailing slash, got %s", cfg.AllowedRoots[0])
	}
}

// 心跳必须显著小于租约，否则一次网络抖动就会导致任务被误回收。
func TestRejectsHeartbeatTooLargeRelativeToLease(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.json")
	content := `{"lease_seconds": 60, "heartbeat_interval_seconds": 40}`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(configPath)
	if err == nil {
		t.Fatal("expected error when heartbeat interval is too large relative to lease")
	}
	if !strings.Contains(err.Error(), "at least 3x") {
		t.Fatalf("expected an explanatory error, got %v", err)
	}
}

func TestRejectsOutOfRangeSettings(t *testing.T) {
	cases := map[string]string{
		"lease too small":     `{"lease_seconds": 10}`,
		"lease too large":     `{"lease_seconds": 99999}`,
		"timeout too small":   `{"task_timeout_seconds": 5}`,
		"cancel grace wrong":  `{"cancel_grace_seconds": 1}`,
		"heartbeat too small": `{"heartbeat_interval_seconds": 1}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "hub.json")
			if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
				t.Fatalf("write config: %v", err)
			}
			if _, err := Load(configPath); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
}
