package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// Config 是 Worker 启动级配置。凭据不在此文件中，见 credentials 包。
type Config struct {
	HubURL                   string   `json:"hub_url"`
	WorkerName               string   `json:"worker_name"`
	Platform                 string   `json:"platform"`
	Hostname                 string   `json:"hostname"`
	DataDir                  string   `json:"data_dir"`
	AllowedRoots             []string `json:"allowed_roots"`
	HeartbeatIntervalSeconds int      `json:"heartbeat_interval_seconds"`
	ClaimPollSeconds         int      `json:"claim_poll_seconds"`
	HTTPTimeoutSeconds       int      `json:"http_timeout_seconds"`
	LeaseRenewSeconds        int      `json:"lease_renew_seconds"`
	GitPath                  string   `json:"git_path"`
	GitTimeoutSeconds        int      `json:"git_timeout_seconds"`
	MaxConcurrency           int      `json:"max_concurrency"`
	OpenCodePath             string   `json:"opencode_path"`
	DefaultModel             string   `json:"default_model"`
	SupportedModels          []string `json:"supported_models"`
	RunTimeoutSeconds        int      `json:"run_timeout_seconds"`
	ExpectedOpenCodeVersion  string   `json:"expected_opencode_version"`
}

// DefaultConfig 返回不包含任何凭据的默认配置。
func DefaultConfig() Config {
	return Config{
		HubURL:                   "http://127.0.0.1:8765",
		WorkerName:               "",
		Platform:                 runtime.GOOS,
		Hostname:                 "",
		DataDir:                  "./data",
		AllowedRoots:             nil,
		HeartbeatIntervalSeconds: 10,
		ClaimPollSeconds:         5,
		HTTPTimeoutSeconds:       30,
		LeaseRenewSeconds:        60,
		GitPath:                  "git",
		GitTimeoutSeconds:        15,
		MaxConcurrency:           1,
		OpenCodePath:             "opencode",
		RunTimeoutSeconds:        1800,
	}
}

// LoadConfig 读取并校验配置文件；相对路径以配置文件所在目录为基准。
func LoadConfig(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		return Config{}, errors.New("config path must not be empty")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return Config{}, fmt.Errorf("resolve config path: %w", err)
	}
	rawContent, err := os.ReadFile(absolutePath)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", absolutePath, err)
	}

	config := DefaultConfig()
	decoder := json.NewDecoder(strings.NewReader(string(rawContent)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", absolutePath, err)
	}

	baseDir := filepath.Dir(absolutePath)
	if config.DataDir == "" {
		config.DataDir = "./data"
	}
	if !filepath.IsAbs(config.DataDir) {
		config.DataDir = filepath.Join(baseDir, config.DataDir)
	}
	config.DataDir = filepath.Clean(config.DataDir)

	if config.Platform == "" {
		config.Platform = runtime.GOOS
	}
	if config.Hostname == "" {
		hostname, hostnameErr := os.Hostname()
		if hostnameErr != nil {
			return Config{}, fmt.Errorf("detect hostname: %w", hostnameErr)
		}
		config.Hostname = hostname
	}

	if err := config.Validate(); err != nil {
		return Config{}, err
	}
	return config, nil
}

// Validate 校验配置；不访问网络，也不创建目录。
func (config *Config) Validate() error {
	if err := validateHubURL(config.HubURL); err != nil {
		return err
	}
	if err := validateWorkerName(config.WorkerName); err != nil {
		return err
	}
	if config.Platform == "" || utf8.RuneCountInString(config.Platform) > 50 {
		return errors.New("platform must be 1-50 characters")
	}
	if config.Hostname == "" || utf8.RuneCountInString(config.Hostname) > 200 {
		return errors.New("hostname must be 1-200 characters")
	}
	if !filepath.IsAbs(config.DataDir) {
		return fmt.Errorf("data_dir must be absolute, got %s", config.DataDir)
	}

	if len(config.AllowedRoots) == 0 {
		return errors.New("allowed_roots must not be empty")
	}
	seenRoots := make(map[string]struct{}, len(config.AllowedRoots))
	for index, rootPath := range config.AllowedRoots {
		if strings.TrimSpace(rootPath) == "" {
			return fmt.Errorf("allowed_roots[%d] must not be empty", index)
		}
		if strings.Contains(rootPath, "..") {
			return fmt.Errorf("allowed_roots[%d] must not contain '..'", index)
		}
		if strings.HasPrefix(rootPath, `\\`) || strings.HasPrefix(rootPath, `//`) {
			return fmt.Errorf("allowed_roots[%d] must not be a UNC path", index)
		}
		if !filepath.IsAbs(rootPath) {
			return fmt.Errorf("allowed_roots[%d] must be absolute", index)
		}
		cleaned := filepath.Clean(rootPath)
		key := strings.ToLower(filepath.ToSlash(cleaned))
		if _, exists := seenRoots[key]; exists {
			return fmt.Errorf("allowed_roots[%d] is duplicated", index)
		}
		seenRoots[key] = struct{}{}
	}

	if config.HeartbeatIntervalSeconds < 1 || config.HeartbeatIntervalSeconds > 600 {
		return errors.New("heartbeat_interval_seconds must be between 1 and 600")
	}
	if config.ClaimPollSeconds < 1 || config.ClaimPollSeconds > 60 {
		return errors.New("claim_poll_seconds must be between 1 and 60")
	}
	if config.HTTPTimeoutSeconds < 1 || config.HTTPTimeoutSeconds > 300 {
		return errors.New("http_timeout_seconds must be between 1 and 300")
	}
	if config.LeaseRenewSeconds < 5 || config.LeaseRenewSeconds > 600 {
		return errors.New("lease_renew_seconds must be between 5 and 600")
	}
	if config.GitTimeoutSeconds < 1 || config.GitTimeoutSeconds > 120 {
		return errors.New("git_timeout_seconds must be between 1 and 120")
	}
	if config.GitPath != "" && config.GitPath != "git" && !filepath.IsAbs(config.GitPath) {
		return errors.New("git_path must be \"git\" or an absolute path")
	}
	if config.MaxConcurrency != 1 {
		return errors.New("max_concurrency must be 1 in the current version")
	}
	if strings.TrimSpace(config.OpenCodePath) == "" {
		return errors.New("opencode_path must not be empty")
	}
	if filepath.IsAbs(config.OpenCodePath) {
		extension := strings.ToLower(filepath.Ext(config.OpenCodePath))
		if extension == ".bat" || extension == ".cmd" || extension == ".ps1" {
			return errors.New("opencode_path must not be a script launcher")
		}
	}
	if config.RunTimeoutSeconds < 5 || config.RunTimeoutSeconds > 86400 {
		return errors.New("run_timeout_seconds must be between 5 and 86400")
	}
	for index, modelName := range config.SupportedModels {
		if strings.TrimSpace(modelName) == "" {
			return fmt.Errorf("supported_models[%d] must not be empty", index)
		}
	}
	if strings.TrimSpace(config.DefaultModel) != "" && len(config.SupportedModels) > 0 {
		defaultModelDeclared := false
		for _, modelName := range config.SupportedModels {
			if modelName == config.DefaultModel {
				defaultModelDeclared = true
				break
			}
		}
		if !defaultModelDeclared {
			return errors.New("default_model must be listed in supported_models")
		}
	}
	// 凭据与状态目录不能被 Agent 可写的项目目录覆盖。
	for _, rootPath := range config.AllowedRoots {
		if pathsOverlap(config.DataDir, rootPath) {
			return fmt.Errorf("data_dir %s must not overlap allowed_root %s",
				config.DataDir, rootPath)
		}
	}
	return nil
}

func pathsOverlap(leftPath, rightPath string) bool {
	return pathContains(leftPath, rightPath) || pathContains(rightPath, leftPath)
}

func pathContains(parentPath, childPath string) bool {
	return security.PathWithinRoot(parentPath, childPath)
}

// CredentialsPath 返回 DPAPI 加密凭据文件路径。
func (config *Config) CredentialsPath() string {
	return filepath.Join(config.DataDir, "worker-credentials.bin")
}

// StatePath 返回本地执行状态文件路径（不含 Claim Token）。
func (config *Config) StatePath() string {
	return filepath.Join(config.DataDir, "worker-state.json")
}

func validateWorkerName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("worker_name must not be empty")
	}
	if utf8.RuneCountInString(trimmed) > 100 {
		return errors.New("worker_name must be at most 100 characters")
	}
	for _, character := range trimmed {
		if character < 0x20 || character == 0x7f {
			return errors.New("worker_name must not contain control characters")
		}
	}
	return nil
}

// validateHubURL 只允许 HTTPS，或受限的本地回环 HTTP。
func validateHubURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("hub_url must not be empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("hub_url is not a valid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("hub_url scheme must be http or https")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return errors.New("hub_url must include a host")
	}
	if parsed.User != nil {
		return errors.New("hub_url must not contain user information")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("hub_url must not contain query or fragment")
	}
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return errors.New("hub_url uses insecure http on a non-loopback host; use https")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}
