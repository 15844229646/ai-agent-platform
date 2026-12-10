package results

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/acmpjob/ai-agent-platform/internal/security"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/results/mapping"
	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/runtime/opencode"
)

// MaxArtifactsPerExecution 与 Hub 单 Execution 产物数量上限一致。
const MaxArtifactsPerExecution = 20

// ErrArtifactLimitReached 表示本 Execution 的产物数量已达上限。
var ErrArtifactLimitReached = errors.New("artifact limit reached")

// RegisteredArtifact 是调用方显式登记的执行产物文件。
type RegisteredArtifact struct {
	Path     string
	Type     string
	Metadata map[string]any
}

// CollectorConfig 是结果采集器配置。
type CollectorConfig struct {
	Store        *Store
	Git          *GitRunner
	DataDir      string
	MaxFileBytes int64
	MaxArtifacts int
	Now          func() time.Time
}

// Collector 把 Runner 事件映射并持久化，同时负责 Git 基线与产物采集。
//
// 它不做任何 Hub 网络请求；上传由 Uploader 独立完成。
type Collector struct {
	config CollectorConfig
}

// NewCollector 创建采集器。
func NewCollector(config CollectorConfig) (*Collector, error) {
	if config.Store == nil {
		return nil, errors.New("result store is required")
	}
	if config.MaxFileBytes <= 0 || config.MaxFileBytes > MaxArtifactFileBytes {
		config.MaxFileBytes = MaxArtifactFileBytes
	}
	if config.MaxArtifacts <= 0 || config.MaxArtifacts > MaxArtifactsPerExecution {
		config.MaxArtifacts = MaxArtifactsPerExecution
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &Collector{config: config}, nil
}

// StartExecution 创建本地执行记录。
func (collector *Collector) StartExecution(meta ExecutionMeta) error {
	return collector.config.Store.BeginExecution(meta)
}

// CaptureBaseline 在执行前记录 Git 基线；失败时返回带上下文的错误。
func (collector *Collector) CaptureBaseline(
	ctx context.Context, root string,
) (*GitBaseline, error) {
	if collector.config.Git == nil {
		return nil, errors.New("git runner is not configured")
	}
	return CaptureGitBaseline(ctx, collector.config.Git, root)
}

// Consume 持续消费 Runner 事件直到通道关闭。
//
// 即使写盘失败也继续读取，避免阻塞 Runner 的 stdout/stderr 读取协程。
func (collector *Collector) Consume(
	ctx context.Context, executionID string, events <-chan opencode.Event,
) *ConsumeResult {
	result := &ConsumeResult{}
	mapper := mapping.NewMapper()
	for event := range events {
		if ctx.Err() != nil {
			// 不再写盘，但继续排空通道，防止 Runner 的事件 emitter 阻塞。
			continue
		}
		records := mapper.Map(event)
		for _, record := range records {
			if err := collector.record(executionID, record); err != nil {
				result.Dropped++
				if result.Err == nil {
					result.Err = err
				}
				continue
			}
			result.Appended++
		}
	}
	return result
}

// ConsumeResult 是事件消费统计；Dropped 表示因存储失败未能落盘的事件。
type ConsumeResult struct {
	Appended int
	Dropped  int
	Err      error
}

// RecordLog 写入一条来自 Worker 自身的执行日志。
func (collector *Collector) RecordLog(executionID, level, content string) error {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	_, err := collector.config.Store.Append(executionID, KindLog, LogPayload{
		Level:     level,
		Content:   security.Redact(content),
		CreatedAt: collector.config.Now().UTC(),
	})
	return err
}

// RecordRuntimeState 记录 Runtime 状态变化（不是伪造的 OpenCode 事件）。
func (collector *Collector) RecordRuntimeState(executionID, state string) error {
	return collector.RecordLog(executionID, "info", "runtime state: "+state)
}

// RecordRuntimeResult 记录最终状态、业务结果与进程退出码。
//
// 三者分开记录，避免把 exit 0 误写成“工具全部成功”。
func (collector *Collector) RecordRuntimeResult(executionID string, result opencode.Result) error {
	content := fmt.Sprintf("runtime finished: state=%s outcome=%s exit_code=%d session=%s",
		result.State, result.Outcome, result.ProcessExitCode, result.SessionID)
	return collector.RecordLog(executionID, "info", content)
}

// Finalize 计算 Git 变化、采集产物并写出结果汇总。
func (collector *Collector) Finalize(
	ctx context.Context,
	executionID, projectRoot string,
	result opencode.Result,
	baseline *GitBaseline,
	registered []RegisteredArtifact,
) (*Summary, error) {
	if err := collector.CaptureArtifacts(ctx, executionID, projectRoot, baseline,
		registered); err != nil && !errors.Is(err, ErrArtifactLimitReached) {
		// 产物失败不掩盖执行结果；记录后继续写汇总。
		_ = collector.RecordLog(executionID, "error", "artifact collection failed: "+err.Error())
	}

	stats, err := collector.config.Store.Stats(executionID)
	if err != nil {
		return nil, err
	}
	summary := BuildSummary(result, stats, countArtifacts(collector.config.Store, executionID),
		collector.gitChanges(ctx, projectRoot, baseline), stats.FailedPermanent)
	summary.GeneratedAt = collector.config.Now().UTC()
	if err := collector.config.Store.SaveSummary(executionID, summary); err != nil {
		return nil, err
	}

	// 把结果汇总本身作为 final_report 产物上传；失败不影响本地 summary.json。
	encoded, err := json.MarshalIndent(summary, "", "  ")
	if err == nil {
		policy, policyErr := NewArtifactPolicy(projectRoot, collector.config.DataDir,
			collector.config.MaxFileBytes)
		if policyErr == nil {
			artifact, collectErr := policy.CollectBytes("final_report", "summary.json",
				encoded, map[string]any{"kind": "execution_summary"})
			if collectErr == nil {
				switch addErr := collector.AddArtifact(executionID, artifact); {
				case addErr == nil:
					summary.ArtifactCount++
					_ = collector.config.Store.SaveSummary(executionID, summary)
				case errors.Is(addErr, ErrArtifactLimitReached):
					_ = collector.RecordLog(executionID, "warn",
						"artifact limit reached; final report artifact was not uploaded")
				default:
					_ = collector.RecordLog(executionID, "error",
						"store final report artifact: "+addErr.Error())
				}
			}
		}
	}
	return &summary, nil
}

// CaptureArtifacts 采集 Git 摘要、显式登记文件与执行摘要。
func (collector *Collector) CaptureArtifacts(
	ctx context.Context,
	executionID, projectRoot string,
	baseline *GitBaseline,
	registered []RegisteredArtifact,
) error {
	policy, err := NewArtifactPolicy(projectRoot, collector.config.DataDir,
		collector.config.MaxFileBytes)
	if err != nil {
		return err
	}
	changes := collector.gitChanges(ctx, projectRoot, baseline)
	if changes != nil {
		if artifact, collectErr := policy.CollectBytes("git_diff", "git diff HEAD",
			[]byte(changes.Diff), map[string]any{
				"mixed":      changes.Mixed,
				"file_count": len(changes.Files),
			}); collectErr == nil {
			if addErr := collector.AddArtifact(executionID, artifact); addErr != nil {
				return addErr
			}
		} else {
			return collectErr
		}
		if artifact, collectErr := policy.CollectBytes("changed_files", "git status",
			[]byte(formatChangedFiles(changes)), map[string]any{
				"mixed": changes.Mixed,
			}); collectErr == nil {
			if addErr := collector.AddArtifact(executionID, artifact); addErr != nil {
				return addErr
			}
		} else {
			return collectErr
		}
		if artifact, collectErr := policy.CollectBytes("git_status", "git status",
			[]byte(changes.Status), nil); collectErr == nil {
			if addErr := collector.AddArtifact(executionID, artifact); addErr != nil {
				return addErr
			}
		} else {
			return collectErr
		}
		if artifact, collectErr := policy.CollectBytes("head_commit", "HEAD",
			[]byte(changes.HeadCommit), nil); collectErr == nil {
			if addErr := collector.AddArtifact(executionID, artifact); addErr != nil {
				return addErr
			}
		} else {
			return collectErr
		}
	}

	for _, item := range registered {
		artifact, collectErr := policy.CollectFile(item.Type, item.Path, item.Metadata)
		if collectErr != nil {
			_ = collector.RecordLog(executionID, "warn",
				fmt.Sprintf("artifact %s rejected: %v", item.Path, collectErr))
			continue
		}
		switch addErr := collector.AddArtifact(executionID, artifact); {
		case addErr == nil:
		case errors.Is(addErr, ErrArtifactLimitReached):
			_ = collector.RecordLog(executionID, "warn",
				"artifact limit reached; later artifacts are skipped")
			return nil
		default:
			return addErr
		}
	}
	return nil
}

// CollectRegisteredArtifact 校验并读取一个显式登记的产物路径。
func (collector *Collector) CollectRegisteredArtifact(
	projectRoot string, item RegisteredArtifact,
) (*CollectedArtifact, error) {
	policy, err := NewArtifactPolicy(projectRoot, collector.config.DataDir,
		collector.config.MaxFileBytes)
	if err != nil {
		return nil, err
	}
	return policy.CollectFile(item.Type, item.Path, item.Metadata)
}

// AddArtifact 先保存本地副本，再写入待上报事件。
func (collector *Collector) AddArtifact(executionID string, artifact *CollectedArtifact) error {
	if artifact == nil {
		return errors.New("artifact is required")
	}
	if countArtifacts(collector.config.Store, executionID) >= collector.config.MaxArtifacts {
		return ErrArtifactLimitReached
	}
	if err := collector.config.Store.SaveArtifact(executionID, artifact.ArtifactID,
		artifact.Content); err != nil {
		return err
	}
	_, err := collector.config.Store.Append(executionID, KindArtifact, ArtifactPayload{
		ArtifactID:   artifact.ArtifactID,
		ArtifactType: artifact.ArtifactType,
		SHA256:       artifact.SHA256,
		SizeBytes:    artifact.SizeBytes,
		MetadataJSON: artifact.MetadataJSON,
	})
	return err
}

func (collector *Collector) record(executionID string, record mapping.Record) error {
	switch EventKind(record.Kind) {
	case KindLog:
		if record.Log == nil {
			return errors.New("log record is empty")
		}
		content := security.Redact(record.Log.Content)
		_, err := collector.config.Store.Append(executionID, KindLog, LogPayload{
			Level:     record.Log.Level,
			Content:   content,
			CreatedAt: record.Log.CreatedAt,
		})
		return err
	case KindStep:
		if record.Step == nil {
			return errors.New("step record is empty")
		}
		_, err := collector.config.Store.Append(executionID, KindStep, StepPayload{
			StepIndex: record.Step.StepIndex,
			StepName:  record.Step.StepName,
			Status:    record.Step.Status,
			Result:    record.Step.Result,
		})
		return err
	case KindCommand:
		if record.Command == nil {
			return errors.New("command record is empty")
		}
		command := CommandPayload{
			Tool:          record.Command.Tool,
			Command:       security.Redact(record.Command.Command),
			OutputExcerpt: security.Redact(record.Command.OutputExcerpt),
			ExitCode:      record.Command.ExitCode,
			StartedAt:     record.Command.StartedAt,
			FinishedAt:    record.Command.FinishedAt,
		}
		_, err := collector.config.Store.Append(executionID, KindCommand, command)
		return err
	default:
		return fmt.Errorf("unsupported record kind %q", record.Kind)
	}
}

func (collector *Collector) gitChanges(
	ctx context.Context, projectRoot string, baseline *GitBaseline,
) *GitChanges {
	if collector.config.Git == nil {
		return nil
	}
	var changes *GitChanges
	var err error
	if baseline != nil {
		changes, err = CollectGitChanges(ctx, collector.config.Git, baseline, projectRoot)
	} else {
		changes, err = CollectUnclassifiedGitChanges(ctx, collector.config.Git, projectRoot)
	}
	if err != nil {
		return nil
	}
	return changes
}

func formatChangedFiles(changes *GitChanges) string {
	builder := &strings.Builder{}
	builder.WriteString("# classification	status	path\n")
	if changes.Mixed {
		builder.WriteString("# mixed changes: cannot distinguish pre-existing user edits from agent edits\n")
	}
	for _, file := range changes.Files {
		builder.WriteString(file.Classification)
		builder.WriteString("\t")
		builder.WriteString(file.StatusCode)
		builder.WriteString("\t")
		builder.WriteString(file.Path)
		builder.WriteString("\n")
	}
	return builder.String()
}

func countArtifacts(store *Store, executionID string) int {
	execution, err := store.execution(executionID)
	if err != nil {
		return 0
	}
	execution.mu.Lock()
	defer execution.mu.Unlock()
	count := 0
	for _, event := range execution.events {
		if event.Kind == KindArtifact {
			count++
		}
	}
	return count
}
