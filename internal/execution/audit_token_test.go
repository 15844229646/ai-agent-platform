package execution_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/domain"
	"github.com/acmpjob/ai-agent-platform/internal/execution"
)

// 审查项：Claim Token 的生成、存储、绑定与失效。
func TestAuditClaimTokenSecurity(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	claim, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	// 1) 前缀与长度
	if len(claim.ClaimToken) < 40 {
		t.Errorf("token 过短: %d 字符", len(claim.ClaimToken))
	}
	if claim.ClaimToken[:3] != "ct_" {
		t.Errorf("token 前缀错误: %q", claim.ClaimToken[:3])
	}
	t.Logf("token 长度=%d, 前缀=%q", len(claim.ClaimToken), claim.ClaimToken[:3])

	// 2) 两次领取的 token 必须不同
	env.createTask(t, "task-2", 40, "")
	claim2, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("Claim2: %v", err)
	}
	if claim.ClaimToken == claim2.ClaimToken {
		t.Error("两次领取生成了相同的 token")
	}
	if claim.ExecutionID == claim2.ExecutionID {
		t.Error("两次领取生成了相同的 execution id")
	}

	// 3) 数据库只存 SHA-256，且与 Go 侧计算一致
	var storedHash string
	if err := env.db.QueryRow(
		`SELECT claim_token_hash FROM task_executions WHERE id = ?`,
		claim.ExecutionID).Scan(&storedHash); err != nil {
		t.Fatalf("read hash: %v", err)
	}
	if storedHash == claim.ClaimToken {
		t.Fatal("数据库中存了明文 token")
	}
	sum := sha256.Sum256([]byte(claim.ClaimToken))
	if storedHash != hex.EncodeToString(sum[:]) {
		t.Error("库内哈希与 Go 计算的 SHA-256 不一致")
	}
	if len(storedHash) != 64 {
		t.Errorf("哈希长度应为 64, 实际 %d", len(storedHash))
	}

	// 4) token 与 execution 绑定：A 的 token 不能操作 B 的 execution
	crossHash := execution.HashClaimToken(claim.ClaimToken)
	_, err = env.service.RenewLease(ctx, claim2.ExecutionID, crossHash)
	if err == nil {
		t.Error("VULNERABILITY: task-1 的 token 成功续租了 task-2 的 execution")
	} else {
		t.Logf("跨 execution 使用 token 被拒（正确）")
	}

	// 5) execution 结束后旧 token 失效
	tokenHash := execution.HashClaimToken(claim.ClaimToken)
	if err := env.service.MarkRunning(ctx, claim.TaskID, claim.ExecutionID, tokenHash); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	if err := env.service.CompleteExecution(
		ctx, claim.TaskID, claim.ExecutionID, tokenHash, "done"); err != nil {
		t.Fatalf("CompleteExecution: %v", err)
	}
	if _, err := env.service.RenewLease(ctx, claim.ExecutionID, tokenHash); err == nil {
		t.Error("VULNERABILITY: execution 结束后旧 token 仍可续租")
	} else {
		t.Logf("结束后旧 token 续租被拒（正确）")
	}
}

// 审查项：同一任务新一轮的 token 不能让旧轮次复活。
func TestAuditOldTokenCannotResurrectOldExecution(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.createTask(t, "task-1", 50, "")
	first, err := env.service.Claim(ctx, "agent-1", nil)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	firstHash := execution.HashClaimToken(first.ClaimToken)

	// 回收第一轮
	if _, err := env.db.Exec(
		`UPDATE task_executions SET lease_expires_at = ? WHERE id = ?`,
		domain.FormatTime(time.Now().UTC().Add(-time.Minute)), first.ExecutionID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if _, err := env.service.ReclaimExpiredExecution(ctx, first.ExecutionID); err != nil {
		t.Fatalf("reclaim: %v", err)
	}

	// 新一轮
	second, err := env.service.Claim(ctx, "agent-2", nil)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}

	// 旧 token 无法让旧 execution 重新 active
	if _, err := env.service.RenewLease(ctx, first.ExecutionID, firstHash); err == nil {
		t.Error("VULNERABILITY: 旧 token 让已回收的 execution 复活")
	}

	// 旧 token 也无法操作新 execution
	crossErr := env.service.MarkRunning(
		ctx, second.TaskID, second.ExecutionID, firstHash)
	if crossErr == nil {
		t.Error("VULNERABILITY: 旧 token 驱动了新 execution")
	}

	// 新 execution 状态未变
	if got := env.executionStatus(t, second.ExecutionID); got != execution.StatusActive {
		t.Errorf("新 execution 被影响: %s", got)
	}
}
