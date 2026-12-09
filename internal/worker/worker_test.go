package worker_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/database"
	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/internal/worker"
)

func openWorkerDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func newWorkerService(t *testing.T) (*worker.Service, *sql.DB) {
	t.Helper()
	db := openWorkerDatabase(t)
	return worker.NewService(db), db
}

func auditCount(t *testing.T, db *sql.DB, action, targetID string) int {
	t.Helper()
	var total int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM audit_events WHERE action = ? AND target_id = ?`,
		action, targetID).Scan(&total); err != nil {
		t.Fatalf("count audit events: %v", err)
	}
	return total
}

func pairWorker(
	t *testing.T, service *worker.Service, name string,
) (*worker.Record, string) {
	t.Helper()
	_, code, _, err := service.CreatePairing(
		context.Background(), name, "windows", "DESKTOP-TEST")
	if err != nil {
		t.Fatalf("create pairing for %s: %v", name, err)
	}
	record, token, err := service.Pair(context.Background(), code)
	if err != nil {
		t.Fatalf("pair %s: %v", name, err)
	}
	return record, token
}

func TestCreatePairingStoresOnlyHash(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()

	pairingID, code, expiresAt, err := service.CreatePairing(
		ctx, "desktop-worker-01", "windows", "DESKTOP-01")
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}
	if pairingID == "" || len(code) < 40 {
		t.Fatalf("pairing id/code too short: id=%q code length=%d", pairingID, len(code))
	}
	if !expiresAt.After(time.Now()) {
		t.Errorf("expires_at must be in the future")
	}

	var storedHash, storedName string
	var consumedAt sql.NullString
	if err := db.QueryRow(`
		SELECT token_hash, name, consumed_at FROM worker_pairing_tokens WHERE id = ?`,
		pairingID).Scan(&storedHash, &storedName, &consumedAt); err != nil {
		t.Fatalf("read pairing: %v", err)
	}
	if storedHash == code {
		t.Fatal("pairing code must not be stored in plaintext")
	}
	if storedHash != security.HashToken(code) {
		t.Errorf("stored hash does not match SHA-256 of code")
	}
	if storedName != "desktop-worker-01" {
		t.Errorf("stored name = %q", storedName)
	}
	if consumedAt.Valid {
		t.Error("new pairing token must not be consumed")
	}
	if auditCount(t, db, "worker.pairing_created", pairingID) != 1 {
		t.Error("worker.pairing_created audit event missing")
	}
}

func TestPairWorkerSuccess(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()

	pairingID, code, _, err := service.CreatePairing(
		ctx, "desktop-worker-01", "windows", "DESKTOP-01")
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}
	record, token, err := service.Pair(ctx, code)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if record.Status() != worker.StatusActive {
		t.Errorf("status = %q, want active", record.Status())
	}
	if record.Name != "desktop-worker-01" || record.Platform != "windows" {
		t.Errorf("unexpected record: %+v", record)
	}
	if len(token) < 40 || token[:6] != security.AgentTokenPrefix {
		t.Errorf("unexpected worker token format: %q", token)
	}
	if token == security.HashToken(token) {
		t.Fatal("token equals its hash")
	}

	var storedHash string
	var tokenVersion int
	if err := db.QueryRow(
		`SELECT token_hash, token_version FROM agents WHERE id = ?`, record.ID).
		Scan(&storedHash, &tokenVersion); err != nil {
		t.Fatalf("read agent: %v", err)
	}
	if storedHash != security.HashToken(token) {
		t.Errorf("stored token hash mismatch")
	}
	if storedHash == token {
		t.Fatal("plaintext token stored in database")
	}
	if tokenVersion != 1 {
		t.Errorf("token_version = %d, want 1", tokenVersion)
	}

	var consumed sql.NullString
	if err := db.QueryRow(
		`SELECT consumed_at FROM worker_pairing_tokens WHERE id = ?`, pairingID).
		Scan(&consumed); err != nil {
		t.Fatalf("read pairing: %v", err)
	}
	if !consumed.Valid {
		t.Error("pairing token must be consumed")
	}
	if auditCount(t, db, "worker.paired", record.ID) != 1 {
		t.Error("worker.paired audit event missing")
	}
}

func TestPairWorkerRejectsInvalidAndReusedCode(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()

	if _, _, err := service.Pair(ctx, "pair_does_not_exist"); !errors.Is(err, worker.ErrPairingInvalid) {
		t.Fatalf("unknown pairing code = %v, want ErrPairingInvalid", err)
	}

	_, code, _, err := service.CreatePairing(ctx, "reuse-worker", "windows", "")
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}
	if _, _, err := service.Pair(ctx, code); err != nil {
		t.Fatalf("first pair: %v", err)
	}
	if _, _, err := service.Pair(ctx, code); !errors.Is(err, worker.ErrPairingConsumed) {
		t.Fatalf("second pair = %v, want ErrPairingConsumed", err)
	}
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM agents WHERE name = ?`, "reuse-worker").Scan(&count); err != nil {
		t.Fatalf("count workers: %v", err)
	}
	if count != 1 {
		t.Errorf("workers named reuse-worker = %d, want 1", count)
	}
}

func TestPairWorkerRejectsExpiredCode(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()

	pairingID, code, _, err := service.CreatePairing(ctx, "expired-worker", "windows", "")
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}
	past := domain.FormatTime(time.Now().UTC().Add(-time.Minute))
	if _, err := db.Exec(
		`UPDATE worker_pairing_tokens SET expires_at = ? WHERE id = ?`, past, pairingID); err != nil {
		t.Fatalf("expire pairing: %v", err)
	}

	if _, _, err := service.Pair(ctx, code); !errors.Is(err, worker.ErrPairingExpired) {
		t.Fatalf("expired pairing = %v, want ErrPairingExpired", err)
	}
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM agents WHERE name = ?`, "expired-worker").Scan(&count); err != nil {
		t.Fatalf("count workers: %v", err)
	}
	if count != 0 {
		t.Errorf("expired pairing created %d workers", count)
	}
}

func TestPairWorkerConcurrentOnlyOneWins(t *testing.T) {
	service, db := newWorkerService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, code, _, err := service.CreatePairing(ctx, "concurrent-worker", "windows", "")
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}

	const goroutines = 8
	var waitGroup sync.WaitGroup
	pairErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, _, pairErrors[slot] = service.Pair(ctx, code)
		}(index)
	}
	waitGroup.Wait()

	successCount := 0
	for index, err := range pairErrors {
		switch {
		case err == nil:
			successCount++
		case errors.Is(err, worker.ErrPairingConsumed), errors.Is(err, worker.ErrPairingInvalid):
		default:
			t.Fatalf("pair %d error = %v", index, err)
		}
	}
	if successCount != 1 {
		t.Fatalf("success count = %d, want 1", successCount)
	}
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM agents WHERE name = ?`, "concurrent-worker").Scan(&count); err != nil {
		t.Fatalf("count workers: %v", err)
	}
	if count != 1 {
		t.Errorf("workers = %d, want 1", count)
	}
}

func TestPairRejectsDuplicateName(t *testing.T) {
	service, _ := newWorkerService(t)
	ctx := context.Background()

	if _, _, _, err := service.CreatePairing(ctx, "duplicate-name", "windows", ""); err != nil {
		t.Fatalf("first pairing: %v", err)
	}
	record, _ := pairWorker(t, service, "duplicate-name")
	if record.Name != "duplicate-name" {
		t.Fatalf("record name = %q", record.Name)
	}

	if _, _, _, err := service.CreatePairing(ctx, "duplicate-name", "windows", ""); !errors.Is(err, worker.ErrWorkerNameTaken) {
		t.Fatalf("duplicate pairing name = %v, want ErrWorkerNameTaken", err)
	}
}

func TestPairAuditFailureRollsBack(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()

	pairingID, code, _, err := service.CreatePairing(ctx, "audit-fail-worker", "windows", "")
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}
	if _, err := db.Exec(`DROP TABLE audit_events`); err != nil {
		t.Fatalf("drop audit table: %v", err)
	}

	if _, _, err := service.Pair(ctx, code); err == nil {
		t.Fatal("pair must fail when audit insert fails")
	}

	var agents int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM agents WHERE name = ?`, "audit-fail-worker").Scan(&agents); err != nil {
		t.Fatalf("count agents: %v", err)
	}
	if agents != 0 {
		t.Errorf("audit failure left %d worker rows", agents)
	}
	var consumed sql.NullString
	if err := db.QueryRow(
		`SELECT consumed_at FROM worker_pairing_tokens WHERE id = ?`, pairingID).
		Scan(&consumed); err != nil {
		t.Fatalf("read pairing: %v", err)
	}
	if consumed.Valid {
		t.Error("pairing token must stay unconsumed after rollback")
	}
}

func TestAuthenticateWorker(t *testing.T) {
	service, _ := newWorkerService(t)
	ctx := context.Background()
	record, token := pairWorker(t, service, "auth-worker")

	authenticated, err := service.Authenticate(ctx, token)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if authenticated.ID != record.ID || authenticated.Name != "auth-worker" {
		t.Errorf("unexpected identity: %+v", authenticated)
	}
	if authenticated.TokenVersion != 1 {
		t.Errorf("token version = %d, want 1", authenticated.TokenVersion)
	}

	for _, badToken := range []string{"", "agent_wrong", token + "x"} {
		if _, err := service.Authenticate(ctx, badToken); !errors.Is(err, worker.ErrUnauthorized) {
			t.Errorf("Authenticate(%q) = %v, want ErrUnauthorized", badToken, err)
		}
	}
}

func TestWorkerLifecycleAndTokenRotation(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()
	record, token := pairWorker(t, service, "lifecycle-worker")

	disabled, err := service.Disable(ctx, record.ID)
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if disabled.Status() != worker.StatusDisabled {
		t.Errorf("status = %q, want disabled", disabled.Status())
	}
	if _, err := service.Authenticate(ctx, token); !errors.Is(err, worker.ErrUnauthorized) {
		t.Errorf("authenticate disabled worker = %v, want ErrUnauthorized", err)
	}
	if auditCount(t, db, "worker.disabled", record.ID) != 1 {
		t.Error("worker.disabled audit event missing")
	}

	enabled, err := service.Enable(ctx, record.ID)
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if enabled.Status() != worker.StatusActive {
		t.Errorf("status = %q, want active", enabled.Status())
	}
	if _, err := service.Authenticate(ctx, token); err != nil {
		t.Errorf("authenticate re-enabled worker: %v", err)
	}
	if auditCount(t, db, "worker.enabled", record.ID) != 1 {
		t.Error("worker.enabled audit event missing")
	}

	rotated, newToken, err := service.RotateToken(ctx, record.ID)
	if err != nil {
		t.Fatalf("RotateToken: %v", err)
	}
	if newToken == token {
		t.Fatal("rotated token must differ")
	}
	if rotated.TokenVersion != 2 {
		t.Errorf("token_version = %d, want 2", rotated.TokenVersion)
	}
	if _, err := service.Authenticate(ctx, token); !errors.Is(err, worker.ErrUnauthorized) {
		t.Errorf("old token must be invalid, got %v", err)
	}
	if _, err := service.Authenticate(ctx, newToken); err != nil {
		t.Errorf("new token must work: %v", err)
	}
	if auditCount(t, db, "worker.token_rotated", record.ID) != 1 {
		t.Error("worker.token_rotated audit event missing")
	}

	revoked, err := service.Revoke(ctx, record.ID)
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if revoked.Status() != worker.StatusRevoked || revoked.RevokedAt == nil {
		t.Errorf("revoked record = %+v", revoked)
	}
	if _, err := service.Authenticate(ctx, newToken); !errors.Is(err, worker.ErrUnauthorized) {
		t.Errorf("authenticate revoked worker = %v, want ErrUnauthorized", err)
	}
	if _, err := service.Enable(ctx, record.ID); !errors.Is(err, worker.ErrWorkerRevoked) {
		t.Errorf("enable revoked worker = %v, want ErrWorkerRevoked", err)
	}
	if _, _, err := service.RotateToken(ctx, record.ID); !errors.Is(err, worker.ErrWorkerRevoked) {
		t.Errorf("rotate revoked worker = %v, want ErrWorkerRevoked", err)
	}
	if _, err := service.Disable(ctx, record.ID); !errors.Is(err, worker.ErrWorkerRevoked) {
		t.Errorf("disable revoked worker = %v, want ErrWorkerRevoked", err)
	}
	if auditCount(t, db, "worker.revoked", record.ID) != 1 {
		t.Error("worker.revoked audit event missing")
	}
}

func TestWorkerStatusAuditFailureRollsBack(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()
	record, _ := pairWorker(t, service, "status-audit-fail")

	if _, err := db.Exec(`DROP TABLE audit_events`); err != nil {
		t.Fatalf("drop audit table: %v", err)
	}
	if _, err := service.Disable(ctx, record.ID); err == nil {
		t.Fatal("disable must fail when audit insert fails")
	}

	var status string
	if err := db.QueryRow(
		`SELECT status FROM agents WHERE id = ?`, record.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status == "disabled" {
		t.Error("disable must roll back when audit fails")
	}
}

func TestHeartbeatUpdatesLastSeenWithoutAudit(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()
	record, _ := pairWorker(t, service, "heartbeat-worker")

	before := auditCount(t, db, "worker.heartbeat", record.ID)
	serverTime, err := service.Heartbeat(ctx, record.ID, "0.1.0", "opencode", "2.2.5")
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if serverTime.IsZero() {
		t.Error("server time must be set")
	}

	var lastSeen sql.NullString
	var status, capabilities string
	if err := db.QueryRow(
		`SELECT last_seen, status, capabilities_json FROM agents WHERE id = ?`, record.ID).
		Scan(&lastSeen, &status, &capabilities); err != nil {
		t.Fatalf("read worker: %v", err)
	}
	if !lastSeen.Valid {
		t.Error("last_seen was not updated")
	}
	if status != "online" {
		t.Errorf("status = %q, want online", status)
	}
	if capabilities == "" || capabilities == "{}" {
		t.Errorf("capabilities_json not updated: %q", capabilities)
	}
	if auditCount(t, db, "worker.heartbeat", record.ID) != before {
		t.Error("heartbeat must not write audit events")
	}

	// disabled 后心跳失败（认证会先失败，这里直接验证服务层条件更新）
	if _, err := service.Disable(ctx, record.ID); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := service.Heartbeat(ctx, record.ID, "0.1.0", "opencode", ""); !errors.Is(err, worker.ErrUnauthorized) {
		t.Errorf("heartbeat disabled = %v, want ErrUnauthorized", err)
	}
}

func TestAuthenticateConcurrent(t *testing.T) {
	service, _ := newWorkerService(t)
	ctx := context.Background()
	_, token := pairWorker(t, service, "concurrent-auth")

	const goroutines = 8
	var waitGroup sync.WaitGroup
	authErrors := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			_, authErrors[slot] = service.Authenticate(ctx, token)
		}(index)
	}
	waitGroup.Wait()

	for index, err := range authErrors {
		if err != nil {
			t.Fatalf("concurrent authenticate %d: %v", index, err)
		}
	}
}

func TestAuditDetailsDoNotContainSecrets(t *testing.T) {
	service, db := newWorkerService(t)
	ctx := context.Background()

	pairingID, pairingCode, _, err := service.CreatePairing(
		ctx, "audit-secret-worker", "windows", "")
	if err != nil {
		t.Fatalf("CreatePairing: %v", err)
	}
	record, token, err := service.Pair(ctx, pairingCode)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}

	rows, err := db.Query(`
		SELECT details_json FROM audit_events
		 WHERE action IN ('worker.pairing_created', 'worker.paired')
		   AND target_id IN (?, ?)`, pairingID, record.ID)
	if err != nil {
		t.Fatalf("read audit details: %v", err)
	}
	defer rows.Close()

	tokenHash := security.HashToken(token)
	pairingHash := security.HashToken(pairingCode)
	for rows.Next() {
		var details string
		if err := rows.Scan(&details); err != nil {
			t.Fatalf("scan audit details: %v", err)
		}
		for _, secret := range []string{token, tokenHash, pairingCode, pairingHash} {
			if strings.Contains(details, secret) {
				t.Errorf("audit details contain secret %q: %s", secret, details)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit details: %v", err)
	}
}

func TestConcurrentRotateAndAuthenticate(t *testing.T) {
	service, _ := newWorkerService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	record, oldToken := pairWorker(t, service, "rotate-race-worker")

	var waitGroup sync.WaitGroup
	var rotateErr, authErr error
	var newToken string
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		_, newToken, rotateErr = service.RotateToken(ctx, record.ID)
	}()
	go func() {
		defer waitGroup.Done()
		_, authErr = service.Authenticate(ctx, oldToken)
	}()
	waitGroup.Wait()

	if rotateErr != nil {
		t.Fatalf("rotate: %v", rotateErr)
	}
	if authErr != nil && !errors.Is(authErr, worker.ErrUnauthorized) {
		t.Fatalf("auth during rotate = %v", authErr)
	}
	if _, err := service.Authenticate(ctx, oldToken); !errors.Is(err, worker.ErrUnauthorized) {
		t.Fatalf("old token after rotate = %v, want ErrUnauthorized", err)
	}
	if _, err := service.Authenticate(ctx, newToken); err != nil {
		t.Fatalf("new token after rotate: %v", err)
	}
}

func TestConcurrentDisableAndHeartbeat(t *testing.T) {
	service, db := newWorkerService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	record, _ := pairWorker(t, service, "disable-heartbeat-worker")

	var waitGroup sync.WaitGroup
	var disableErr, heartbeatErr error
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		_, disableErr = service.Disable(ctx, record.ID)
	}()
	go func() {
		defer waitGroup.Done()
		_, heartbeatErr = service.Heartbeat(ctx, record.ID, "0.1.0", "opencode", "")
	}()
	waitGroup.Wait()

	if disableErr != nil {
		t.Fatalf("disable: %v", disableErr)
	}
	if heartbeatErr != nil && !errors.Is(heartbeatErr, worker.ErrUnauthorized) {
		t.Fatalf("heartbeat during disable = %v", heartbeatErr)
	}
	var status string
	if err := db.QueryRow(
		`SELECT status FROM agents WHERE id = ?`, record.ID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "disabled" {
		t.Errorf("status = %q, want disabled", status)
	}
}

func TestListAndGetWorkers(t *testing.T) {
	service, _ := newWorkerService(t)
	ctx := context.Background()

	pairWorker(t, service, "list-worker-a")
	pairWorker(t, service, "list-worker-b")
	pairWorker(t, service, "list-worker-c")

	records, total, err := service.List(ctx, 2, 1)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 3 || len(records) != 2 {
		t.Fatalf("list = %d/%d, want 2/3", len(records), total)
	}
	for _, record := range records {
		if record.ID == "" || record.Name == "" {
			t.Errorf("incomplete record: %+v", record)
		}
	}

	if _, err := service.Get(ctx, "missing-worker"); !errors.Is(err, worker.ErrWorkerNotFound) {
		t.Fatalf("Get missing = %v, want ErrWorkerNotFound", err)
	}
}

func TestConcurrentDisableAndRevokeConverges(t *testing.T) {
	service, db := newWorkerService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	record, _ := pairWorker(t, service, "concurrent-lifecycle")

	var waitGroup sync.WaitGroup
	var disableErr, revokeErr error
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		_, disableErr = service.Disable(ctx, record.ID)
	}()
	go func() {
		defer waitGroup.Done()
		_, revokeErr = service.Revoke(ctx, record.ID)
	}()
	waitGroup.Wait()

	if revokeErr != nil {
		t.Fatalf("revoke: %v", revokeErr)
	}
	if disableErr != nil && !errors.Is(disableErr, worker.ErrWorkerRevoked) {
		t.Fatalf("disable error = %v", disableErr)
	}
	var revokedAt sql.NullString
	if err := db.QueryRow(
		`SELECT token_revoked_at FROM agents WHERE id = ?`, record.ID).Scan(&revokedAt); err != nil {
		t.Fatalf("read revoked_at: %v", err)
	}
	if !revokedAt.Valid {
		t.Error("worker must end up revoked")
	}
}
