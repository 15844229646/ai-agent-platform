package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "worker.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func validConfigJSON(t *testing.T) string {
	t.Helper()
	root := filepath.ToSlash(t.TempDir())
	return `{
		"hub_url": "http://127.0.0.1:8765",
		"worker_name": "worker-test",
		"platform": "windows",
		"hostname": "test-host",
		"data_dir": "./data",
		"allowed_roots": ["` + root + `"],
		"heartbeat_interval_seconds": 10,
		"claim_poll_seconds": 5,
		"http_timeout_seconds": 30,
		"lease_renew_seconds": 60,
		"max_concurrency": 1
	}`
}

func TestLoadConfigDefaultsAndRelativeDataDir(t *testing.T) {
	path := writeConfigFile(t, validConfigJSON(t))
	config, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if config.Platform != "windows" || config.Hostname != "test-host" {
		t.Errorf("platform/hostname = %s/%s", config.Platform, config.Hostname)
	}
	expectedDataDir := filepath.Join(filepath.Dir(path), "data")
	if config.DataDir != expectedDataDir {
		t.Errorf("data_dir = %s, want %s", config.DataDir, expectedDataDir)
	}
	if config.MaxConcurrency != 1 {
		t.Errorf("max_concurrency = %d", config.MaxConcurrency)
	}
	if config.CredentialsPath() != filepath.Join(expectedDataDir, "worker-credentials.bin") {
		t.Errorf("credentials path = %s", config.CredentialsPath())
	}
}

func TestLoadConfigRejectsUnknownFields(t *testing.T) {
	path := writeConfigFile(t, strings.Replace(validConfigJSON(t), `"max_concurrency": 1`,
		`"max_concurrency": 1, "unknown_field": true`, 1))
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("unknown field must be rejected")
	}
}

func TestLoadConfigRejectsInvalidHubURL(t *testing.T) {
	cases := map[string]string{
		"ftp scheme":     "ftp://127.0.0.1:8765",
		"remote http":    "http://example.com:8765",
		"userinfo":       "https://user:pass@example.com",
		"query":          "https://example.com?token=x",
		"missing host":   "http://",
		"non-loopback 0": "http://0.0.0.0:8765",
	}
	for name, hubURL := range cases {
		t.Run(name, func(t *testing.T) {
			content := strings.Replace(validConfigJSON(t), "http://127.0.0.1:8765", hubURL, 1)
			if _, err := LoadConfig(writeConfigFile(t, content)); err == nil {
				t.Fatalf("hub_url %s must be rejected", hubURL)
			}
		})
	}
}

func TestLoadConfigAllowsHTTPSRemote(t *testing.T) {
	content := strings.Replace(validConfigJSON(t), "http://127.0.0.1:8765",
		"https://hub.example.com", 1)
	if _, err := LoadConfig(writeConfigFile(t, content)); err != nil {
		t.Fatalf("https remote rejected: %v", err)
	}
}

func TestLoadConfigValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(string) string
	}{
		{"empty name", func(content string) string {
			return strings.Replace(content, `"worker-test"`, `""`, 1)
		}},
		{"empty roots", func(content string) string {
			start := strings.Index(content, `"allowed_roots": [`)
			end := strings.Index(content[start:], "]") + start
			return content[:start] + `"allowed_roots": []` + content[end+1:]
		}},
		{"relative root", func(content string) string {
			marker := `"allowed_roots": ["`
			start := strings.Index(content, marker)
			if start < 0 {
				return content
			}
			valueStart := start + len(marker)
			valueEnd := strings.Index(content[valueStart:], `"`) + valueStart
			return content[:valueStart] + "relative-root" + content[valueEnd:]
		}},
		{"hex heartbeat", func(content string) string {
			return strings.Replace(content, `"heartbeat_interval_seconds": 10`,
				`"heartbeat_interval_seconds": 0`, 1)
		}},
		{"concurrency", func(content string) string {
			return strings.Replace(content, `"max_concurrency": 1`, `"max_concurrency": 2`, 1)
		}},
		{"relative git path", func(content string) string {
			return strings.Replace(content, `"max_concurrency": 1`,
				`"max_concurrency": 1, "git_path": "tools/git"`, 1)
		}},
		{"git timeout", func(content string) string {
			return strings.Replace(content, `"max_concurrency": 1`,
				`"max_concurrency": 1, "git_timeout_seconds": 0`, 1)
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			content := testCase.mutate(validConfigJSON(t))
			if _, err := LoadConfig(writeConfigFile(t, content)); err == nil {
				t.Fatal("config must be rejected")
			}
		})
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing config must fail")
	}
}

func TestReadPairingCodeFromEnvironment(t *testing.T) {
	t.Setenv("WORKER_PAIRING_CODE", "  pair_abc  ")
	code, err := readPairingCode()
	if err != nil {
		t.Fatalf("read pairing code: %v", err)
	}
	if code != "pair_abc" {
		t.Errorf("code = %q", code)
	}
}

func TestCanonicalHubURL(t *testing.T) {
	cases := map[string]string{
		"HTTP://127.0.0.1:8765/":   "http://127.0.0.1:8765",
		"https://Example.COM/hub/": "https://example.com/hub",
	}
	for input, expected := range cases {
		if actual := canonicalHubURL(input); actual != expected {
			t.Errorf("canonicalHubURL(%q) = %q, want %q", input, actual, expected)
		}
	}
}

func TestLoadConfigRejectsDataDirInsideAllowedRoot(t *testing.T) {
	root := filepath.ToSlash(t.TempDir())
	content := `{
		"hub_url": "http://127.0.0.1:8765",
		"worker_name": "worker-test",
		"platform": "windows",
		"hostname": "test-host",
		"data_dir": "` + root + `/data",
		"allowed_roots": ["` + root + `"],
		"heartbeat_interval_seconds": 10,
		"claim_poll_seconds": 5,
		"http_timeout_seconds": 30,
		"lease_renew_seconds": 60,
		"max_concurrency": 1
	}`
	if _, err := LoadConfig(writeConfigFile(t, content)); err == nil {
		t.Fatal("data_dir inside allowed_roots must be rejected")
	}
}
