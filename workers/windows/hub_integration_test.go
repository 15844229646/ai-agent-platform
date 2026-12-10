package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/event"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
	"github.com/acmpjob/ai-agent-platform/internal/httpapi"
	"github.com/acmpjob/ai-agent-platform/internal/project"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/worker"
	workerclient "github.com/acmpjob/ai-agent-platform/workers/windows/internal/client"
)

type hubTestEnv struct {
	db      *sql.DB
	server  *httptest.Server
	root    string
	project string
}

func newHubTestEnv(t *testing.T) *hubTestEnv {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	root := t.TempDir()
	pathChecker, err := security.NewPathChecker([]string{root}, true)
	if err != nil {
		t.Fatalf("path checker: %v", err)
	}
	projectService, err := project.NewService(db, pathChecker)
	if err != nil {
		t.Fatalf("project service: %v", err)
	}
	taskService := execution.NewService(db, execution.Config{
		LeaseSeconds: 300,
		ArtifactsDir: filepath.Join(t.TempDir(), "artifacts"),
	}, nil)
	workerService := worker.NewService(db)
	bus := event.NewBus(32)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	hostGuard, err := security.NewHostGuard(listener.Addr().String(), nil)
	if err != nil {
		listener.Close()
		t.Fatalf("host guard: %v", err)
	}
	handler := httpapi.New(db, bus, logger, httpapi.ServerInfo{
		Version: "test", StartTime: time.Now(), AllowedRoots: []string{root},
	}, pathChecker, hostGuard, projectService, taskService, workerService)

	server := httptest.NewUnstartedServer(handler)
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	projectID := "project-integration"
	if _, err := db.Exec(`
		INSERT INTO projects (id, name, root_path, root_path_key, created_at, updated_at)
		VALUES (?, 'integration', ?, ?, ?, ?)`,
		projectID, filepath.ToSlash(root),
		strings.ToLower(filepath.ToSlash(root)), now, now); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return &hubTestEnv{db: db, server: server, root: root, project: projectID}
}

func (env *hubTestEnv) insertTask(t *testing.T, taskID, model string) {
	t.Helper()
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	if _, err := env.db.Exec(`
		INSERT INTO tasks (id, project_id, title, description, priority, model,
		                   created_at, updated_at)
		VALUES (?, ?, 'integration task', 'integration description', 50, ?, ?, ?)`,
		taskID, env.project, model, now, now); err != nil {
		t.Fatalf("insert task: %v", err)
	}
}

func (env *hubTestEnv) taskStatus(t *testing.T, taskID string) string {
	t.Helper()
	var status string
	if err := env.db.QueryRow(`SELECT status FROM tasks WHERE id = ?`, taskID).Scan(&status); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	return status
}

func (env *hubTestEnv) createPairing(t *testing.T, workerName string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"name": workerName, "platform": "windows", "hostname": "integration-host",
	})
	response, err := http.Post(env.server.URL+"/api/v1/workers/pairing",
		"application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("create pairing: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(response.Body)
		t.Fatalf("create pairing status = %d, body = %s", response.StatusCode, raw)
	}
	var payload struct {
		PairingCode string `json:"pairing_code"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("decode pairing: %v", err)
	}
	return payload.PairingCode
}

func TestWorkerClientAgainstRealHub(t *testing.T) {
	env := newHubTestEnv(t)
	pairingCode := env.createPairing(t, "worker-integration")

	pairClient, err := workerclient.New(workerclient.Options{
		BaseURL: env.server.URL, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("pair client: %v", err)
	}
	pairResult, err := pairClient.Pair(context.Background(), pairingCode)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}

	hubClient, err := workerclient.New(workerclient.Options{
		BaseURL: env.server.URL, Token: pairResult.Token, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("hub client: %v", err)
	}
	ctx := context.Background()
	heartbeat, err := hubClient.Heartbeat(ctx, "test", "worker", "test")
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if heartbeat.WorkerID != pairResult.Worker.ID {
		t.Errorf("heartbeat worker = %s", heartbeat.WorkerID)
	}

	// Claim → Start → Renew → Complete
	env.insertTask(t, "task-integration-complete", "model-a")
	claim, err := hubClient.Claim(ctx, []string{"model-a"})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claim.Empty || claim.ExecutionID == "" {
		t.Fatalf("claim = %+v", claim)
	}
	if _, err := hubClient.Start(ctx, claim.ExecutionID, claim.ClaimToken); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := hubClient.Renew(ctx, claim.ExecutionID, claim.ClaimToken); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if _, err := hubClient.Complete(ctx, claim.ExecutionID, claim.ClaimToken, "done"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if status := env.taskStatus(t, "task-integration-complete"); status != "review" {
		t.Errorf("task status after complete = %s", status)
	}

	// Claim → Release
	env.insertTask(t, "task-integration-release", "model-a")
	claim, err = hubClient.Claim(ctx, []string{"model-a"})
	if err != nil {
		t.Fatalf("second Claim: %v", err)
	}
	if claim.Empty {
		t.Fatal("second claim is empty")
	}
	if _, err := hubClient.Release(ctx, claim.ExecutionID, claim.ClaimToken, "test release"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if status := env.taskStatus(t, "task-integration-release"); status != "pending" {
		t.Errorf("task status after release = %s", status)
	}
	// 释放后的任务会重新排队；本测试改用新任务验证 Fail，避免再次领到它。
	if _, err := env.db.Exec(
		`UPDATE tasks SET status = 'cancelled' WHERE id = ?`, "task-integration-release"); err != nil {
		t.Fatalf("retire released task: %v", err)
	}

	// Claim → Start → Fail
	env.insertTask(t, "task-integration-fail", "model-a")
	claim, err = hubClient.Claim(ctx, []string{"model-a"})
	if err != nil {
		t.Fatalf("third Claim: %v", err)
	}
	if claim.Empty {
		t.Fatal("third claim is empty")
	}
	if _, err := hubClient.Start(ctx, claim.ExecutionID, claim.ClaimToken); err != nil {
		t.Fatalf("third Start: %v", err)
	}
	if _, err := hubClient.Fail(ctx, claim.ExecutionID, claim.ClaimToken,
		"integration_failure", "intentional"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if status := env.taskStatus(t, "task-integration-fail"); status != "failed" {
		t.Errorf("task status after fail = %s", status)
	}

	// 错误 Token 必须被识别为认证失败。
	badClient, err := workerclient.New(workerclient.Options{
		BaseURL: env.server.URL, Token: "agent_invalid", Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("bad client: %v", err)
	}
	if _, err := badClient.Heartbeat(ctx, "test", "worker", "test"); err == nil {
		t.Fatal("invalid token heartbeat should fail")
	}
}
