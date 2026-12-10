package config

import (
	"os"
	"os/exec"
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

func prepareArtifactsDir(t *testing.T, dataDir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataDir, "artifacts"), 0o755); err != nil {
		t.Fatalf("prepare artifacts dir: %v", err)
	}
}

func makeJunction(t *testing.T, linkPath, targetPath string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junction is Windows-only")
	}
	command := exec.Command("cmd", "/c", "mklink", "/J", linkPath, targetPath)
	if output, err := command.CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v (%s)", err, strings.TrimSpace(string(output)))
	}
}

func makeSymlink(t *testing.T, linkPath, targetPath string) {
	t.Helper()
	if err := os.Symlink(targetPath, linkPath); err == nil {
		return
	}
	if runtime.GOOS == "windows" {
		command := exec.Command("cmd", "/c", "mklink", "/D", linkPath, targetPath)
		if output, err := command.CombinedOutput(); err == nil {
			return
		} else {
			t.Skipf("cannot create directory symlink (privilege): %v (%s)",
				err, strings.TrimSpace(string(output)))
		}
	}
	t.Skip("symlink unavailable in this environment")
}

func TestValidateArtifactsLocationPhysical(t *testing.T) {
	t.Run("separate dirs", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		prepareArtifactsDir(t, dataDir)
		allowedRoot := filepath.Join(base, "projects")
		if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
			t.Fatalf("mkdir allowed root: %v", err)
		}
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{allowedRoot}}
		if err := cfg.ValidateArtifactsLocation(); err != nil {
			t.Fatalf("separate dirs rejected: %v", err)
		}
	})

	t.Run("artifacts inside allowed root", func(t *testing.T) {
		base := t.TempDir()
		allowedRoot := filepath.Join(base, "projects")
		dataDir := filepath.Join(allowedRoot, "data")
		prepareArtifactsDir(t, dataDir)
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{allowedRoot}}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("artifacts inside allowed root must be rejected")
		}
	})

	t.Run("allowed root inside artifacts", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		prepareArtifactsDir(t, dataDir)
		allowedRoot := filepath.Join(dataDir, "artifacts", "project")
		if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
			t.Fatalf("mkdir allowed root: %v", err)
		}
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{allowedRoot}}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("allowed root inside artifacts must be rejected")
		}
	})

	t.Run("prefix similar but not nested", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		prepareArtifactsDir(t, dataDir)
		allowedRoot := filepath.Join(base, "data2")
		if err := os.MkdirAll(allowedRoot, 0o755); err != nil {
			t.Fatalf("mkdir allowed root: %v", err)
		}
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{allowedRoot}}
		if err := cfg.ValidateArtifactsLocation(); err != nil {
			t.Fatalf("prefix-similar dirs rejected: %v", err)
		}
	})

	t.Run("unresolvable artifacts", func(t *testing.T) {
		base := t.TempDir()
		cfg := Config{DataDir: filepath.Join(base, "missing-data")}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("missing artifacts dir must be rejected")
		}
	})

	t.Run("unresolvable allowed root", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		prepareArtifactsDir(t, dataDir)
		cfg := Config{
			DataDir:      dataDir,
			AllowedRoots: []string{filepath.Join(base, "missing-root")},
		}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("missing allowed root must be rejected")
		}
	})

	t.Run("windows case insensitive", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows-only case-insensitive path test")
		}
		base := t.TempDir()
		dataDir := filepath.Join(base, "CaseData")
		prepareArtifactsDir(t, dataDir)
		caseVariant := strings.ToUpper(filepath.Join(dataDir, "artifacts"))
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{caseVariant}}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("case-insensitive overlap must be rejected on Windows")
		}
	})

	t.Run("junction artifacts into allowed root", func(t *testing.T) {
		base := t.TempDir()
		allowedRoot := filepath.Join(base, "projects")
		target := filepath.Join(allowedRoot, "hidden")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		dataDir := filepath.Join(base, "data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatalf("mkdir data: %v", err)
		}
		makeJunction(t, filepath.Join(dataDir, "artifacts"), target)
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{allowedRoot}}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("junction artifacts into allowed root must be rejected")
		}
	})

	t.Run("symlink artifacts into allowed root", func(t *testing.T) {
		base := t.TempDir()
		allowedRoot := filepath.Join(base, "projects")
		target := filepath.Join(allowedRoot, "hidden")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		dataDir := filepath.Join(base, "data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatalf("mkdir data: %v", err)
		}
		makeSymlink(t, filepath.Join(dataDir, "artifacts"), target)
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{allowedRoot}}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("symlink artifacts into allowed root must be rejected")
		}
	})

	t.Run("junction allowed root into artifacts", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		prepareArtifactsDir(t, dataDir)
		target := filepath.Join(dataDir, "artifacts", "inner")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		linkPath := filepath.Join(base, "projects-link")
		makeJunction(t, linkPath, target)
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{linkPath}}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("junction allowed root into artifacts must be rejected")
		}
	})

	t.Run("symlink allowed root into artifacts", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		prepareArtifactsDir(t, dataDir)
		target := filepath.Join(dataDir, "artifacts", "inner")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		linkPath := filepath.Join(base, "projects-link")
		makeSymlink(t, linkPath, target)
		cfg := Config{DataDir: dataDir, AllowedRoots: []string{linkPath}}
		if err := cfg.ValidateArtifactsLocation(); err == nil {
			t.Fatal("symlink allowed root into artifacts must be rejected")
		}
	})
}

// P1-T9/P1-T13: lease_sweep_interval_seconds out of range rejected at Load
func TestRejectsSweepIntervalOutOfRange(t *testing.T) {
	cases := map[string]string{
		"zero":                `{"lease_sweep_interval_seconds": 0}`,
		"negative":            `{"lease_sweep_interval_seconds": -5}`,
		"too small":           `{"lease_sweep_interval_seconds": 4}`,
		"too large":           `{"lease_sweep_interval_seconds": 301}`,
		"not less than lease": `{"lease_seconds": 120, "lease_sweep_interval_seconds": 120}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "hub.json")
			if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
				t.Fatalf("write config: %v", err)
			}
			_, err := Load(configPath)
			if err == nil {
				t.Fatalf("expected error for %s", name)
			}
			if !strings.Contains(err.Error(), "lease_sweep_interval_seconds") {
				t.Fatalf("expected sweep error for %s, got %v", name, err)
			}
		})
	}
}

func TestAcceptsSweepIntervalValidRange(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.LeaseSweepIntervalSecs != 30 {
		t.Fatalf("default = %d, want 30", cfg.LeaseSweepIntervalSecs)
	}
	configPath := filepath.Join(t.TempDir(), "hub.json")
	content := `{"lease_sweep_interval_seconds": 45}`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err = Load(configPath)
	if err != nil {
		t.Fatalf("Load valid: %v", err)
	}
	if cfg.LeaseSweepIntervalSecs != 45 {
		t.Fatalf("got %d, want 45", cfg.LeaseSweepIntervalSecs)
	}
}
