package results

import (
	"time"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
)

// GitSummary 是结果汇总中的 Git 变化统计。
type GitSummary struct {
	HeadCommit       string `json:"head_commit"`
	Mixed            bool   `json:"mixed"`
	AgentFiles       int    `json:"agent_files"`
	PreexistingFiles int    `json:"preexisting_files"`
	MixedFiles       int    `json:"mixed_files"`
}

// Summary 是一次执行的本地结果汇总。
//
// 三个结果维度必须分开保存：
//   - RuntimeState：Runner 生命周期（succeeded / failed / cancelled ...）
//   - RuntimeOutcome：OpenCode 会话业务结果（completed / tool_failed ...）
//   - ProcessExitCode：进程退出码
//
// HubExecutionOutcome 不在本阶段写入；HubOutcomeRecommendation 只是建议，
// 不代表已经调用 complete / fail。
type Summary struct {
	ExecutionID              string      `json:"execution_id"`
	TaskID                   string      `json:"task_id"`
	RuntimeState             string      `json:"runtime_state"`
	RuntimeOutcome           string      `json:"runtime_outcome"`
	ProcessExitCode          int         `json:"process_exit_code"`
	OpenCodeVersion          string      `json:"opencode_version"`
	SessionID                string      `json:"session_id"`
	StartedAt                time.Time   `json:"started_at"`
	FinishedAt               time.Time   `json:"finished_at"`
	DurationMS               int64       `json:"duration_ms"`
	ToolFailures             int         `json:"tool_failures"`
	PermissionDenied         int         `json:"permission_denied"`
	RuntimeErrors            int         `json:"runtime_errors"`
	ParseErrors              int         `json:"parse_errors"`
	OutputLimited            bool        `json:"output_limited"`
	ArtifactCount            int         `json:"artifact_count"`
	UploadedArtifactCount    int         `json:"uploaded_artifact_count"`
	PendingEventCount        int         `json:"pending_event_count"`
	UploadFailures           int         `json:"upload_failures"`
	Git                      *GitSummary `json:"git,omitempty"`
	HubOutcomeRecommendation string      `json:"hub_outcome_recommendation"`
	GeneratedAt              time.Time   `json:"generated_at"`
}

// BuildSummary 组装结果汇总；UploadedArtifactCount 等字段由 RefreshSummary 后续更新。
func BuildSummary(
	result opencode.Result,
	stats ExecutionStats,
	artifactCount int,
	gitChanges *GitChanges,
	uploadFailures int,
) Summary {
	summary := Summary{
		ExecutionID:       result.ExecutionID,
		TaskID:            result.TaskID,
		RuntimeState:      string(result.State),
		RuntimeOutcome:    string(result.Outcome),
		ProcessExitCode:   result.ProcessExitCode,
		OpenCodeVersion:   result.OpenCodeVersion,
		SessionID:         result.SessionID,
		StartedAt:         result.StartedAt,
		FinishedAt:        result.EndedAt,
		ToolFailures:      result.ToolFailures,
		PermissionDenied:  result.PermissionDenied,
		RuntimeErrors:     result.RuntimeErrors,
		ParseErrors:       result.ParseErrors,
		OutputLimited:     result.OutputLimit,
		ArtifactCount:     artifactCount,
		PendingEventCount: stats.Pending + stats.Uploading,
		UploadFailures:    uploadFailures,
		GeneratedAt:       time.Now().UTC(),
	}
	if !result.StartedAt.IsZero() && !result.EndedAt.IsZero() {
		summary.DurationMS = result.EndedAt.Sub(result.StartedAt).Milliseconds()
	}
	if gitChanges != nil {
		gitSummary := &GitSummary{
			HeadCommit: gitChanges.HeadCommit,
			Mixed:      gitChanges.Mixed,
		}
		for _, file := range gitChanges.Files {
			switch file.Classification {
			case ChangeAgent:
				gitSummary.AgentFiles++
			case ChangePreexisting:
				gitSummary.PreexistingFiles++
			case ChangeMixed:
				gitSummary.MixedFiles++
			}
		}
		summary.Git = gitSummary
	}
	summary.HubOutcomeRecommendation = recommendHubOutcome(result.Outcome)
	return summary
}

// recommendHubOutcome 是明确的映射建议，不是已经执行的 Hub 操作。
//
// completed → review；其余非成功结果建议 failed；
// 用户取消建议 release（回到队列），不伪造 completed。
func recommendHubOutcome(outcome opencode.Outcome) string {
	switch outcome {
	case opencode.OutcomeCompleted:
		return "review"
	case opencode.OutcomeCancelled, opencode.OutcomeTimedOut:
		return "failed"
	case opencode.OutcomeToolFailed:
		return "failed"
	case opencode.OutcomePermissionDenied:
		return "failed"
	case opencode.OutcomeRuntimeError:
		return "failed"
	case opencode.OutcomeProcessError:
		return "failed"
	case opencode.OutcomeOutputLimit:
		return "failed"
	default:
		return "failed"
	}
}

// SummaryFailureCode 给出与 HubOutcomeRecommendation=failed 对应的错误码建议。
func SummaryFailureCode(outcome opencode.Outcome) string {
	switch outcome {
	case opencode.OutcomeCompleted:
		return ""
	case opencode.OutcomeToolFailed:
		return "tool_failed"
	case opencode.OutcomePermissionDenied:
		return "permission_denied"
	case opencode.OutcomeRuntimeError:
		return "runtime_error"
	case opencode.OutcomeProcessError:
		return "process_error"
	case opencode.OutcomeCancelled:
		return "cancelled"
	case opencode.OutcomeTimedOut:
		return "timeout"
	case opencode.OutcomeOutputLimit:
		return "output_limit"
	default:
		return "runtime_unknown"
	}
}
