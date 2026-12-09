// Hub 可执行入口。
//
// 只做装配：读配置 → 开库 → 迁移 → 建路由 → 起 HTTP → 等信号退出。
// 任何业务逻辑都不应该出现在这里（见 AGENTS.md 第 3 节）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/config"
	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/event"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/httpapi"
	"github.com/acmpjob/ai-agent-platform/internal/project"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/worker"
)

// version 由构建时 -ldflags 覆盖，未覆盖时显示 dev。
var version = "0.1.0-dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "hub failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "", "path to hub config json (default: configs/hub.json if it exists)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	resolvedConfigPath := *configPath
	if resolvedConfigPath == "" {
		defaultPath := filepath.Join("configs", "hub.json")
		if _, err := os.Stat(defaultPath); err == nil {
			resolvedConfigPath = defaultPath
		}
	}

	appConfig, err := config.Load(resolvedConfigPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := appConfig.EnsureDataDir(); err != nil {
		return err
	}
	// 启动时用真实物理路径校验 Artifacts 根与 allowed_roots 不重叠。
	if err := appConfig.ValidateArtifactsLocation(); err != nil {
		return err
	}

	logger.Info("starting hub",
		"version", version,
		"listen_addr", appConfig.ListenAddr,
		"database_path", appConfig.DatabasePath,
		"config_path", resolvedConfigPath,
	)

	// 路径白名单是硬约束：全仓只在这里构造一次，向下传递。
	var pathChecker *security.PathChecker
	if len(appConfig.AllowedRoots) > 0 {
		pathChecker, err = security.NewPathChecker(appConfig.AllowedRoots, true)
		if err != nil {
			return fmt.Errorf("build path checker: %w", err)
		}
		logger.Info("allowed roots configured", "roots", pathChecker.Roots())
	} else {
		logger.Warn("no allowed_roots configured; project creation will be rejected until this is set")
	}

	db, err := database.Open(appConfig.DatabasePath)
	if err != nil {
		return err
	}
	defer db.Close()

	pragmas, err := database.InitializePRAGMAs(db)
	if err != nil {
		return fmt.Errorf("initialize pragmas: %w", err)
	}
	logger.Info("sqlite ready", "pragmas", pragmas)

	migrationResult, err := database.Migrate(db)
	if err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	logger.Info("migrations up to date",
		"version", migrationResult.Version,
		"applied", migrationResult.Applied,
	)

	hostGuard, err := security.NewHostGuard(appConfig.ListenAddr, nil)
	if err != nil {
		return fmt.Errorf("build host guard: %w", err)
	}
	logger.Info("host/origin guard configured", "allowed_origins", hostGuard.AllowedOrigins())

	bus := event.NewBus(256)
	startTime := time.Now()

	// 项目管理依赖 PathChecker：没有白名单就不构造服务，接口返回 503 而不是放行。
	var projectService *project.Service
	if pathChecker != nil {
		projectService, err = project.NewService(db, pathChecker)
		if err != nil {
			return fmt.Errorf("build project service: %w", err)
		}
	}

	// 任务创建与领取共用同一个执行服务（租约、Token、状态机都在这里）。
	taskService := execution.NewService(db, execution.Config{
		LeaseSeconds: appConfig.LeaseSeconds,
		ArtifactsDir: appConfig.ArtifactsDir(),
	}, busPublisher{bus: bus})

	// 启动时修复中断的上传并清理超时临时/孤儿文件；失败只记录，不阻塞服务。
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
	cleanupResult, cleanupErr := taskService.CleanupArtifacts(cleanupCtx)
	cleanupCancel()
	if cleanupErr != nil {
		logger.Warn("artifact cleanup failed", "error", cleanupErr)
	} else if cleanupResult != nil &&
		(cleanupResult.StaleUploads > 0 || cleanupResult.RemovedTemps > 0 ||
			cleanupResult.RemovedOrphans > 0 || cleanupResult.MissingFiles > 0) {
		logger.Info("artifact cleanup completed",
			"stale_uploads", cleanupResult.StaleUploads,
			"removed_temps", cleanupResult.RemovedTemps,
			"removed_orphans", cleanupResult.RemovedOrphans,
			"missing_files", cleanupResult.MissingFiles,
		)
	}

	// Worker 身份复用 agents 表；服务负责配对、认证与生命周期。
	workerService := worker.NewService(db)

	handler := httpapi.New(db, bus, logger, httpapi.ServerInfo{
		Version:      version,
		StartTime:    startTime,
		DatabasePath: appConfig.DatabasePath,
		ListenAddr:   appConfig.ListenAddr,
		MigrationVer: migrationResult.Version,
		AllowedRoots: appConfig.AllowedRoots,
		EventBus:     bus,
	}, pathChecker, hostGuard, projectService, taskService, workerService)

	httpServer := &http.Server{
		Addr:              appConfig.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("http listening", "addr", "http://"+appConfig.ListenAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}()

	shutdownSignals := make(chan os.Signal, 1)
	signal.Notify(shutdownSignals, os.Interrupt, syscall.SIGTERM)

	select {
	case receiveErr := <-serverErrors:
		return fmt.Errorf("http server: %w", receiveErr)
	case receivedSignal := <-shutdownSignals:
		logger.Info("shutdown signal received", "signal", receivedSignal.String())
	}

	shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownContext); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}

	logger.Info("hub stopped")
	return nil
}

// busPublisher 把 event.Bus 适配成 execution.Publisher 的窄接口。
//
// 事件类型在领域包用字符串表示，event.Bus 用 event.Type。适配放在装配层，
// 避免 execution 反向依赖 event 包。
type busPublisher struct {
	bus *event.Bus
}

func (publisher busPublisher) Publish(eventType string, data any) {
	publisher.bus.Publish(event.Type(eventType), data)
}
