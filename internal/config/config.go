// Package config 负责加载 Hub 的运行配置。
//
// 配置来源优先级：环境变量 > 配置文件 > 内置默认值。
// 只有「需要重启才生效」的设置放这里；界面上可改的放 hub_settings 表。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/acmpjob/ai-agent-platform/internal/security"
)

// Config 是 Hub 的启动级配置。
//
// 注意：AllowedRoots 是安全边界，只能通过配置文件修改，不提供 API 修改入口。
// 界面上可改的运行级设置放 hub_settings 表（见 docs/database-design.md 2.12）。
type Config struct {
	ListenAddr               string   `json:"listen_addr"`
	DataDir                  string   `json:"data_dir"`
	DatabasePath             string   `json:"database_path"`
	AllowedRoots             []string `json:"allowed_roots"`
	LeaseSeconds             int      `json:"lease_seconds"`
	TaskTimeoutSeconds       int      `json:"task_timeout_seconds"`
	LogRetentionDays         int      `json:"log_retention_days"`
	CancelGraceSeconds       int      `json:"cancel_grace_seconds"`
	HeartbeatIntervalSeconds int      `json:"heartbeat_interval_seconds"`
	AgentOfflineAfterSecs    int      `json:"agent_offline_after_seconds"`
	LeaseSweepIntervalSecs   int      `json:"lease_sweep_interval_seconds"`
	AllowNonLoopback         bool     `json:"allow_non_loopback"`
	LogLevel                 string   `json:"log_level"`
}

// Default 返回内置默认值。默认只绑定回环地址，数据放当前目录下的 data。
func Default() Config {
	return Config{
		ListenAddr:               "127.0.0.1:8765",
		DataDir:                  "./data",
		DatabasePath:             "./data/hub.db",
		AllowedRoots:             nil,
		LeaseSeconds:             300,
		TaskTimeoutSeconds:       1800,
		LogRetentionDays:         30,
		CancelGraceSeconds:       60,
		HeartbeatIntervalSeconds: 10,
		AgentOfflineAfterSecs:    60,
		LeaseSweepIntervalSecs:   30,
		AllowNonLoopback:         false,
		LogLevel:                 "info",
	}
}

// Load 读取配置文件并应用环境变量覆盖。
// path 为空时只用默认值加环境变量。
func Load(path string) (Config, error) {
	cfg := Default()

	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config %s: %w", path, err)
		}
	}

	applyEnv(&cfg)

	if err := cfg.normalize(); err != nil {
		return cfg, err
	}
	return cfg, cfg.validate()
}

// applyEnv 用环境变量覆盖，便于临时起一个不同端口验证而不改文件。
func applyEnv(cfg *Config) {
	if value := os.Getenv("HUB_LISTEN_ADDR"); value != "" {
		cfg.ListenAddr = value
	}
	if value := os.Getenv("HUB_DATA_DIR"); value != "" {
		cfg.DataDir = value
	}
	if value := os.Getenv("HUB_DATABASE_PATH"); value != "" {
		cfg.DatabasePath = value
	}
	if value := os.Getenv("HUB_LOG_LEVEL"); value != "" {
		cfg.LogLevel = value
	}
	if value := os.Getenv("HUB_ALLOW_NON_LOOPBACK"); value == "1" || strings.EqualFold(value, "true") {
		cfg.AllowNonLoopback = true
	}
}

// normalize 统一路径形式，去掉尾部分隔符并转成绝对路径。
func (cfg *Config) normalize() error {
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	cfg.DataDir = dataDir

	if cfg.DatabasePath == "" {
		cfg.DatabasePath = filepath.Join(dataDir, "hub.db")
	} else if !filepath.IsAbs(cfg.DatabasePath) {
		cfg.DatabasePath = filepath.Join(dataDir, filepath.Base(cfg.DatabasePath))
	}

	for index, rootPath := range cfg.AllowedRoots {
		absolutePath, err := filepath.Abs(rootPath)
		if err != nil {
			return fmt.Errorf("resolve allowed root %q: %w", rootPath, err)
		}
		cfg.AllowedRoots[index] = filepath.ToSlash(filepath.Clean(absolutePath))
	}
	return nil
}

// validate 只做「明显错误」的拦截，业务校验留给使用方。
func (cfg *Config) validate() error {
	if cfg.LeaseSeconds < 60 || cfg.LeaseSeconds > 1800 {
		return fmt.Errorf("lease_seconds must be between 60 and 1800, got %d", cfg.LeaseSeconds)
	}
	if cfg.TaskTimeoutSeconds < 60 || cfg.TaskTimeoutSeconds > 7200 {
		return fmt.Errorf("task_timeout_seconds must be between 60 and 7200, got %d", cfg.TaskTimeoutSeconds)
	}
	if cfg.CancelGraceSeconds < 10 || cfg.CancelGraceSeconds > 600 {
		return fmt.Errorf("cancel_grace_seconds must be between 10 and 600, got %d", cfg.CancelGraceSeconds)
	}
	if cfg.HeartbeatIntervalSeconds < 5 || cfg.HeartbeatIntervalSeconds > 60 {
		return fmt.Errorf("heartbeat_interval_seconds must be between 5 and 60, got %d", cfg.HeartbeatIntervalSeconds)
	}
	// 心跳必须显著小于租约，否则一次网络抖动就会导致误回收。
	if cfg.HeartbeatIntervalSeconds*3 > cfg.LeaseSeconds {
		return fmt.Errorf(
			"heartbeat_interval_seconds (%d) is too large relative to lease_seconds (%d): "+
				"lease should be at least 3x the heartbeat interval",
			cfg.HeartbeatIntervalSeconds, cfg.LeaseSeconds,
		)
	}
	if cfg.LogRetentionDays <= 0 {
		return errors.New("log_retention_days must be positive")
	}

	host, _, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen_addr %q is not host:port: %w", cfg.ListenAddr, err)
	}
	if !isLoopbackHost(host) && !cfg.AllowNonLoopback {
		return fmt.Errorf("listen_addr %q is not loopback; set allow_non_loopback=true to override", cfg.ListenAddr)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}

// EnsureDataDir 创建数据目录（含 artifacts 子目录）。
func (cfg *Config) EnsureDataDir() error {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", cfg.DataDir, err)
	}
	artifactsDir := filepath.Join(cfg.DataDir, "artifacts")
	if err := os.MkdirAll(artifactsDir, 0o755); err != nil {
		return fmt.Errorf("create artifacts dir %s: %w", artifactsDir, err)
	}
	return nil
}

// ArtifactsDir 返回 Hub 管理 Artifact 的根目录。
func (cfg *Config) ArtifactsDir() string {
	return filepath.Join(cfg.DataDir, "artifacts")
}

// ValidateArtifactsLocation 确保 Artifact 根目录与任何 allowed_roots 在
// **真实物理路径**层面不重叠。
//
// 双向检查：Artifacts 位于项目根内会污染工作区；项目根位于 Artifacts 内
// 会让「清理孤儿文件」有机会碰触项目文件。两者都拒绝启动。
//
// 所有路径都必须实际存在且可解析（含 symlink / junction）。解析失败即
// 拒绝启动，绝不降级成词法比较后继续运行。
func (cfg *Config) ValidateArtifactsLocation() error {
	artifactsDir := cfg.ArtifactsDir()
	resolvedArtifacts, err := security.ResolveRealPath(artifactsDir)
	if err != nil {
		return fmt.Errorf("resolve artifacts dir %s: %w", artifactsDir, err)
	}

	for _, rootPath := range cfg.AllowedRoots {
		resolvedRoot, err := security.ResolveRealPath(rootPath)
		if err != nil {
			return fmt.Errorf("resolve allowed root %s: %w", rootPath, err)
		}
		if pathsOverlap(resolvedRoot, resolvedArtifacts) {
			return fmt.Errorf(
				"artifacts dir %s (resolved %s) overlaps allowed root %s (resolved %s); "+
					"move data_dir outside allowed_roots",
				artifactsDir, resolvedArtifacts, rootPath, resolvedRoot)
		}
	}
	return nil
}

// pathsOverlap 判断两个绝对路径是否相等或互为父子目录。
func pathsOverlap(left, right string) bool {
	return pathContains(left, right) || pathContains(right, left)
}

func pathContains(parentPath, childPath string) bool {
	parent := filepath.Clean(parentPath)
	child := filepath.Clean(childPath)
	if runtime.GOOS == "windows" {
		// Windows 路径大小写不敏感；filepath.Rel 本身按元素比较，需先统一大小写。
		parent = strings.ToLower(parent)
		child = strings.ToLower(child)
	}
	relativePath, err := filepath.Rel(parent, child)
	if err != nil || filepath.IsAbs(relativePath) {
		return false
	}
	if relativePath == "." {
		return true
	}
	return relativePath != ".." &&
		!strings.HasPrefix(relativePath, ".."+string(filepath.Separator))
}
