// Package main 是 Windows Agent Worker 的入口。
//
// 只实现配置、配对、凭据、Hub 客户端、心跳、Execution 客户端方法与
// 本地状态，并由 P3 的 run 命令自动领取任务、驱动 OpenCode 执行与回传（见 run_loop.go）。
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/client"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/credentials"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/execstate"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/instance"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/results"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/verify"
)

// version 由构建时 -ldflags 覆盖。
var version = "0.1.0-dev"

const (
	runtimeName = "worker"
	usageText   = `用法: agent-worker [--config <path>] <command>

命令:
  version        显示版本
  check-config   加载并校验配置
  check-hub      检查 Hub 连通性与 Worker Token
  pair           使用 Pairing Code 配对（环境变量 WORKER_PAIRING_CODE 或 stdin）
  heartbeat      启动心跳循环（Ctrl+C 退出）
  run            自动执行主循环：Claim→执行→回传（Ctrl+C 优雅关停）
  status         显示本地执行状态
`
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(arguments []string) error {
	flags := flag.NewFlagSet("agent-worker", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	configPath := flags.String("config", defaultConfigPath(), "worker config file")
	flags.Usage = func() { fmt.Fprint(os.Stderr, usageText) }
	if err := flags.Parse(arguments); err != nil {
		return err
	}

	command := "help"
	if flags.NArg() > 0 {
		command = flags.Arg(0)
	}
	switch command {
	case "help":
		fmt.Fprint(os.Stdout, usageText)
		return nil
	case "version":
		fmt.Printf("agent-worker %s\n", version)
		return nil
	case "check-config":
		return commandCheckConfig(*configPath)
	case "check-hub":
		return commandCheckHub(*configPath)
	case "pair":
		return commandPair(*configPath)
	case "heartbeat":
		return commandHeartbeat(*configPath)
	case "run":
		return commandRun(*configPath)
	case "status":
		return commandStatus(*configPath)
	default:
		fmt.Fprint(os.Stderr, usageText)
		return fmt.Errorf("unknown command %q", command)
	}
}

func defaultConfigPath() string {
	if fromEnv := strings.TrimSpace(os.Getenv("AGENT_WORKER_CONFIG")); fromEnv != "" {
		return fromEnv
	}
	return "worker.json"
}

func commandCheckConfig(path string) error {
	config, err := loadConfigForRun(path)
	if err != nil {
		return err
	}
	gitValidator, err := verify.NewGitValidator(
		config.GitPath, time.Duration(config.GitTimeoutSeconds)*time.Second)
	if err != nil {
		return err
	}
	fmt.Printf("hub_url: %s\n", config.HubURL)
	fmt.Printf("worker_name: %s\n", config.WorkerName)
	fmt.Printf("platform: %s\n", config.Platform)
	fmt.Printf("hostname: %s\n", config.Hostname)
	fmt.Printf("data_dir: %s\n", config.DataDir)
	fmt.Printf("allowed_roots: %d\n", len(config.AllowedRoots))
	fmt.Printf("heartbeat_interval_seconds: %d\n", config.HeartbeatIntervalSeconds)
	fmt.Printf("claim_poll_seconds: %d\n", config.ClaimPollSeconds)
	fmt.Printf("http_timeout_seconds: %d\n", config.HTTPTimeoutSeconds)
	fmt.Printf("lease_renew_seconds: %d\n", config.LeaseRenewSeconds)
	fmt.Printf("max_concurrency: %d\n", config.MaxConcurrency)
	fmt.Printf("git_path: %s\n", gitValidator.Path())
	fmt.Printf("credentials_present: %t\n", credentials.NewSystemStore(config.DataDir).Exists())
	return nil
}

func commandCheckHub(path string) error {
	config, err := loadConfigForRun(path)
	if err != nil {
		return err
	}
	credential, err := loadCredential(config)
	if err != nil {
		return err
	}
	hubClient, err := newHubClient(config, credential.Token)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(config.HTTPTimeoutSeconds)*time.Second)
	defer cancel()

	if err := hubClient.CheckHealth(ctx); err != nil {
		return fmt.Errorf("hub health check failed: %w", err)
	}
	heartbeat, err := hubClient.Heartbeat(ctx, version, runtimeName, version)
	if err != nil {
		if errors.Is(err, client.ErrUnauthorized) {
			return errors.New("worker token is invalid or the worker is disabled; re-pair required")
		}
		return fmt.Errorf("worker authentication check failed: %w", err)
	}
	fmt.Printf("hub: reachable\n")
	fmt.Printf("worker_id: %s\n", heartbeat.WorkerID)
	fmt.Printf("status: %s\n", heartbeat.Status)
	fmt.Printf("server_time: %s\n", heartbeat.ServerTime.UTC().Format(time.RFC3339))
	return nil
}

func commandPair(path string) error {
	config, err := loadConfigForRun(path)
	if err != nil {
		return err
	}
	lock, err := instance.Acquire(config.WorkerName)
	if err != nil {
		return err
	}
	defer lock.Release()

	store := credentials.NewSystemStore(config.DataDir)
	if store.Exists() {
		return fmt.Errorf("credentials already exist at %s; delete them explicitly to re-pair", store.Path())
	}

	pairingCode, err := readPairingCode()
	if err != nil {
		return err
	}
	hubClient, err := client.New(client.Options{
		BaseURL: config.HubURL,
		Timeout: time.Duration(config.HTTPTimeoutSeconds) * time.Second,
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(config.HTTPTimeoutSeconds)*time.Second)
	defer cancel()

	result, err := hubClient.Pair(ctx, pairingCode)
	if err != nil {
		return fmt.Errorf("pair with hub: %w", err)
	}
	if result.Worker.Name != config.WorkerName {
		fmt.Fprintf(os.Stderr,
			"warning: paired worker name %q differs from config worker_name %q; update the config\n",
			result.Worker.Name, config.WorkerName)
	}
	if err := store.Save(credentials.Data{
		HubURL:     canonicalHubURL(config.HubURL),
		WorkerID:   result.Worker.ID,
		WorkerName: result.Worker.Name,
		Token:      result.Token,
	}); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	fmt.Printf("paired worker: %s (%s)\n", result.Worker.Name, result.Worker.ID)
	fmt.Println("credentials saved with platform protection")
	return nil
}

func commandHeartbeat(path string) error {
	config, err := loadConfigForRun(path)
	if err != nil {
		return err
	}
	credential, err := loadCredential(config)
	if err != nil {
		return err
	}
	lock, err := instance.Acquire(config.WorkerName)
	if err != nil {
		return err
	}
	defer lock.Release()

	state, err := execstate.Open(config.StatePath())
	if err != nil {
		return err
	}
	if state.Snapshot().Active() {
		fmt.Fprintf(os.Stderr,
			"warning: active execution %s recorded; recovery is deferred to a later phase\n",
			state.Snapshot().ExecutionID)
	}

	hubClient, err := newHubClient(config, credential.Token)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	runner := client.NewHeartbeatRunner(hubClient, client.HeartbeatOptions{
		Interval:       time.Duration(config.HeartbeatIntervalSeconds) * time.Second,
		Version:        version,
		Runtime:        runtimeName,
		RuntimeVersion: version,
		Logger:         logger,
		OnSuccess: func(serverTime time.Time) {
			if err := state.MarkHeartbeat(serverTime); err != nil {
				logger.Warn("persist heartbeat time failed", "error", err)
			}
		},
	})

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	if err := runner.Start(ctx); err != nil {
		return err
	}
	fmt.Println("heartbeat started; press Ctrl+C to stop")
	<-ctx.Done()
	runner.Stop()
	if err := runner.Wait(); err != nil {
		if errors.Is(err, client.ErrUnauthorized) {
			return errors.New("worker token is invalid or the worker is disabled; heartbeat stopped")
		}
		return err
	}
	fmt.Println("heartbeat stopped")
	return nil
}

func commandStatus(path string) error {
	config, err := loadConfigForRun(path)
	if err != nil {
		return err
	}
	state, err := execstate.Open(config.StatePath())
	if err != nil {
		return err
	}
	snapshot := state.Snapshot()
	fmt.Printf("worker_id: %s\n", snapshot.WorkerID)
	fmt.Printf("credentials_present: %t\n", credentials.NewSystemStore(config.DataDir).Exists())
	if snapshot.Active() {
		fmt.Printf("active_execution: %s\n", snapshot.ExecutionID)
		fmt.Printf("active_task: %s\n", snapshot.TaskID)
		fmt.Printf("project_root: %s\n", snapshot.ProjectRoot)
		fmt.Printf("phase: %s\n", snapshot.Phase)
	} else {
		fmt.Println("active_execution: none")
	}
	if snapshot.LastHeartbeatAt != nil {
		fmt.Printf("last_heartbeat_at: %s\n", snapshot.LastHeartbeatAt.UTC().Format(time.RFC3339))
	}
	if snapshot.LastRenewAt != nil {
		fmt.Printf("last_renew_at: %s\n", snapshot.LastRenewAt.UTC().Format(time.RFC3339))
	}
	if snapshot.LeaseExpiresAt != nil {
		fmt.Printf("lease_expires_at: %s\n", snapshot.LeaseExpiresAt.UTC().Format(time.RFC3339))
	}
	if snapshot.Active() {
		fmt.Println("recovery: run does not reuse claim tokens; confirm hub execution ended/reclaimed and no opencode process tree remains, then remove the local state file manually")
	}
	return nil
}

// commandRun 是 P3 W1 自动执行入口：装配客户端/Runner/Collector/Uploader/执行状态后进入轮询主循环。
// 进程重启恢复（P3-12，不自动恢复）：状态文件残留 Active 且 Claim Token 不落盘时，该轮无法续跑，
// 拒绝启动新 Claim。人工恢复步骤：1) 在 Hub 控制台确认该 execution 已结束或已由 Sweep 回收；
// 2) 确认旧 OpenCode 进程树已不存在；3) 备份后手动删除本地状态文件。仅租约时间过期不自动清空，
// 不自动重试旧 execution。
func commandRun(path string) error {
	config, err := loadConfigForRun(path)
	if err != nil {
		return err
	}
	credential, err := loadCredential(config)
	if err != nil {
		return err
	}
	lock, err := instance.Acquire(config.WorkerName)
	if err != nil {
		return err
	}
	defer lock.Release()

	state, err := execstate.Open(config.StatePath())
	if err != nil {
		return err
	}
	if snapshot := state.Snapshot(); snapshot.Active() {
		return fmt.Errorf("active execution %s recorded from previous process; claim token is not persisted and cannot be resumed, refusing to start new claims until state is inspected (phase=%s will be reclaimed by hub lease sweep)", snapshot.ExecutionID, snapshot.Phase)
	}

	hubClient, err := newHubClient(config, credential.Token)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// 凭据中的 WorkerID 是启动身份；为空时用心跳确认一次（不把空 ID 写进 ExecutionMeta）。
	workerID := credential.WorkerID
	if workerID == "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(config.HTTPTimeoutSeconds)*time.Second)
		heartbeatResult, heartbeatErr := hubClient.Heartbeat(ctx, version, runtimeName, version)
		cancel()
		if heartbeatErr != nil {
			return fmt.Errorf("confirm worker identity via heartbeat: %w", heartbeatErr)
		}
		workerID = heartbeatResult.WorkerID
	}

	runtimeWorker, err := buildRuntime(config, workerID, hubClient, state, logger)
	if err != nil {
		return err
	}
	defer runtimeWorker.store.Close()

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	if err := runtimeWorker.uploader.Start(ctx); err != nil {
		return fmt.Errorf("start result uploader: %w", err)
	}
	defer runtimeWorker.uploader.Close()

	// Worker 心跳与 Execution 续租分离：心跳只上报在线状态，续租由 renewLoop 单独负责。
	heartbeatRunner := client.NewHeartbeatRunner(hubClient, client.HeartbeatOptions{
		Interval:       time.Duration(config.HeartbeatIntervalSeconds) * time.Second,
		Version:        version,
		Runtime:        runtimeName,
		RuntimeVersion: version,
		Logger:         logger,
		OnSuccess: func(at time.Time) {
			if heartbeatErr := state.MarkHeartbeat(at); heartbeatErr != nil {
				logger.Warn("persist heartbeat time failed; local timestamp stale only, not latching claims", "worker_id", workerID, "error", heartbeatErr)
			}
		},
	})
	if err := heartbeatRunner.Start(ctx); err != nil {
		return fmt.Errorf("start worker heartbeat: %w", err)
	}
	defer func() {
		heartbeatRunner.Stop()
		_ = heartbeatRunner.Wait()
	}()

	fmt.Println("worker run loop started; press Ctrl+C to stop")
	runErr := runtimeWorker.runLoop(ctx)
	heartbeatRunner.Stop()
	if waitErr := heartbeatRunner.Wait(); waitErr != nil && runErr == nil {
		runErr = waitErr
	}
	if runErr != nil {
		return runErr
	}
	fmt.Println("worker run loop stopped")
	return nil
}

var _ = results.KindLog
var _ = opencode.OutcomeCompleted

// loadConfigForRun 在加载配置后创建 data_dir 并做真实物理路径隔离检查。
func loadConfigForRun(path string) (Config, error) {
	config, err := LoadConfig(path)
	if err != nil {
		return Config{}, err
	}
	if err := os.MkdirAll(config.DataDir, 0o700); err != nil {
		return Config{}, fmt.Errorf("create data_dir: %w", err)
	}
	if err := verify.ValidateDataDirIsolation(config.DataDir, config.AllowedRoots); err != nil {
		return Config{}, err
	}
	return config, nil
}

func loadCredential(config Config) (*credentials.Data, error) {
	store := credentials.NewSystemStore(config.DataDir)
	data, err := store.Load()
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, errors.New("worker credentials not found; run the pair command first")
	}
	if err != nil {
		return nil, fmt.Errorf("load credentials: %w", err)
	}
	if canonicalHubURL(data.HubURL) != canonicalHubURL(config.HubURL) {
		return nil, errors.New("credentials belong to a different hub_url; re-pair required")
	}
	return data, nil
}

func newHubClient(config Config, token string) (*client.Client, error) {
	return client.New(client.Options{
		BaseURL: config.HubURL,
		Token:   token,
		Timeout: time.Duration(config.HTTPTimeoutSeconds) * time.Second,
	})
}

func readPairingCode() (string, error) {
	if fromEnv := strings.TrimSpace(os.Getenv("WORKER_PAIRING_CODE")); fromEnv != "" {
		return fromEnv, nil
	}
	fmt.Fprint(os.Stderr, "pairing code: ")
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		if strings.TrimSpace(line) == "" {
			return "", fmt.Errorf("read pairing code: %w", err)
		}
	}
	code := strings.TrimSpace(line)
	if code == "" {
		return "", errors.New("pairing code must not be empty")
	}
	return code, nil
}

func canonicalHubURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return strings.TrimRight(strings.TrimSpace(rawURL), "/")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	return strings.TrimRight(parsed.String(), "/")
}
