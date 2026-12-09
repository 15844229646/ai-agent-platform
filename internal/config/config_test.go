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

func TestValidateArtifactsLocation(t *testing.T) {
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "projects")
	if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
		t.Fatalf("mkdir allowed root: %v", err)
	}

	separate := Config{DataDir: filepath.Join(base, "data"), AllowedRoots: []string{allowedRoot}}
	if err := separate.ValidateArtifactsLocation(); err != nil {
		t.Fatalf("separate dirs rejected: %v", err)
	}

	insideRoot := Config{
		DataDir:      filepath.Join(allowedRoot, "data"),
		AllowedRoots: []string{allowedRoot},
	}
	if err := insideRoot.ValidateArtifactsLocation(); err == nil {
		t.Fatal("artifacts inside allowed root must be rejected")
	}

	rootInsideArtifacts := Config{
		DataDir:      filepath.Join(base, "data2"),
		AllowedRoots: []string{filepath.Join(base, "data2", "artifacts", "project")},
	}
	if err := rootInsideArtifacts.ValidateArtifactsLocation(); err == nil {
		t.Fatal("allowed root inside artifacts must be rejected")
	}

	if runtime.GOOS == "windows" {
		caseOnly := Config{
			DataDir:      filepath.Join(base, "data3"),
			AllowedRoots: []string{strings.ToUpper(filepath.Join(base, "data3", "artifacts"))},
		}
		if err := caseOnly.ValidateArtifactsLocation(); err == nil {
			t.Fatal("case-insensitive overlap must be rejected on Windows")
		}
	}
}
