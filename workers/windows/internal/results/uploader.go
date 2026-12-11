package results

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/acmpjob/ai-agent-platform/workers/windows/internal/client"
)

const (
	defaultUploadAttempts    = 5
	defaultUploadBaseBackoff = 500 * time.Millisecond
	defaultUploadMaxBackoff  = 30 * time.Second
	defaultUploadBatch       = 50
	defaultUploadConcurrency = 2
)

var (
	// ErrUploadAuth 表示认证/授权失败，必须停止上报。
	ErrUploadAuth = errors.New("result upload stopped: authentication failed")
	// ErrUploadLeaseLost 表示 Execution 已不归本 Worker，停止上报。
	ErrUploadLeaseLost = errors.New("result upload stopped: execution lease lost")
	// ErrUploadIncomplete 表示 Flush 超时或仍有待上报事件。
	ErrUploadIncomplete = errors.New("result upload did not finish")
	// ErrUploadRetryExhausted 表示重试次数用尽，事件保留在本地。
	ErrUploadRetryExhausted = errors.New("result upload retries exhausted")
)

// Reporter 是上传器依赖的 Hub 能力；client.Client 实现该接口。
type Reporter interface {
	AppendLogs(ctx context.Context, executionID, claimToken string,
		entries []client.LogEntry) (*client.LogsResult, error)
	UpsertStep(ctx context.Context, executionID, claimToken string,
		update client.StepUpdate) (*client.StepResult, error)
	ReportCommand(ctx context.Context, executionID, claimToken string,
		report client.CommandReport) (*client.CommandResult, error)
	UploadArtifact(ctx context.Context, executionID, claimToken string,
		upload client.ArtifactUpload, content io.Reader) (*client.ArtifactResult, error)
}

// UploaderConfig 是上传器配置。
type UploaderConfig struct {
	Store                   *Store
	Reporter                Reporter
	MaxAttempts             int
	BaseBackoff             time.Duration
	MaxBackoff              time.Duration
	BatchSize               int
	MaxConcurrentExecutions int
	Now                     func() time.Time
	Sleep                   func(ctx context.Context, duration time.Duration) error
}

// Uploader 在独立 goroutine 中把本地事件上报到 Hub。
//
// Runner 的 stdout/stderr 读取协程只写 Store，不经过本组件。
type Uploader struct {
	config UploaderConfig

	mu      sync.Mutex
	targets map[string]*uploadTarget
	started bool
	ctx     context.Context
	cancel  context.CancelFunc
	wait    sync.WaitGroup
	closed  bool

	semaphore chan struct{}
}

type uploadTarget struct {
	claimToken string
	trigger    chan struct{}
	lastErr    error
	stopped    bool
	running    bool
	ctx        context.Context
	cancel     context.CancelFunc
}

type uploadDisposition int

const (
	dispositionSuccess uploadDisposition = iota
	dispositionRetry
	dispositionPermanent
	dispositionAlreadyApplied
	dispositionAuth
	dispositionLease
	dispositionCancelled
)

// NewUploader 创建上传器；不启动后台循环。
func NewUploader(config UploaderConfig) (*Uploader, error) {
	if config.Store == nil {
		return nil, errors.New("result store is required")
	}
	if config.Reporter == nil {
		return nil, errors.New("hub reporter is required")
	}
	if config.MaxAttempts <= 0 {
		config.MaxAttempts = defaultUploadAttempts
	}
	if config.BaseBackoff <= 0 {
		config.BaseBackoff = defaultUploadBaseBackoff
	}
	if config.MaxBackoff <= 0 {
		config.MaxBackoff = defaultUploadMaxBackoff
	}
	if config.BatchSize <= 0 || config.BatchSize > 100 {
		config.BatchSize = defaultUploadBatch
	}
	if config.MaxConcurrentExecutions <= 0 {
		config.MaxConcurrentExecutions = defaultUploadConcurrency
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Sleep == nil {
		config.Sleep = sleepWithContext
	}
	return &Uploader{
		config:    config,
		targets:   make(map[string]*uploadTarget),
		semaphore: make(chan struct{}, config.MaxConcurrentExecutions),
	}, nil
}

// Register 保存某个 Execution 的 Claim Token（只在内存中），并准备上传循环。
func (uploader *Uploader) Register(executionID, claimToken string) error {
	if strings.TrimSpace(executionID) == "" || strings.TrimSpace(claimToken) == "" {
		return errors.New("execution id and claim token are required")
	}
	uploader.mu.Lock()
	if uploader.closed {
		uploader.mu.Unlock()
		return errors.New("result uploader is closed")
	}
	target := uploader.targets[executionID]
	if target == nil {
		target = &uploadTarget{trigger: make(chan struct{}, 1)}
		uploader.targets[executionID] = target
	}
	if target.cancel != nil {
		target.cancel()
	}
	parent := uploader.ctx
	if parent == nil {
		parent = context.Background()
	}
	execCtx, execCancel := context.WithCancel(parent)
	target.ctx = execCtx
	target.cancel = execCancel
	target.claimToken = claimToken
	target.stopped = false
	target.lastErr = nil
	started := uploader.started
	uploader.mu.Unlock()

	if started {
		uploader.startTarget(executionID, target)
	}
	return nil
}

// Start 启动后台上传循环；ctx 结束时停止接收新任务。
func (uploader *Uploader) Start(ctx context.Context) error {
	uploader.mu.Lock()
	if uploader.started {
		uploader.mu.Unlock()
		return nil
	}
	uploader.started = true
	uploader.ctx, uploader.cancel = context.WithCancel(ctx)
	targets := make(map[string]*uploadTarget, len(uploader.targets))
	for executionID, target := range uploader.targets {
		targets[executionID] = target
	}
	uploader.mu.Unlock()

	for executionID, target := range targets {
		uploader.startTarget(executionID, target)
	}
	return nil
}

// Unregister 注销某个 Execution 的上传目标：清空 Claim Token 并停止其循环。
// 已落盘事件不会被删除；注销后该 Execution 不再被 Flush 等待。
func (uploader *Uploader) Unregister(executionID string) {
	uploader.mu.Lock()
	target := uploader.targets[executionID]
	var cancel context.CancelFunc
	if target != nil {
		target.claimToken = ""
		target.stopped = true
		cancel = target.cancel
		target.cancel = nil
		target.ctx = nil
		delete(uploader.targets, executionID)
	}
	uploader.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if target != nil {
		select {
		case target.trigger <- struct{}{}:
		default:
		}
	}
}

// execContextFor 返回该 execution 的上传 context；未注册或已取消时返回可判定的错误上下文。
func (uploader *Uploader) execContextFor(executionID string) (context.Context, *uploadTarget) {
	uploader.mu.Lock()
	defer uploader.mu.Unlock()
	target := uploader.targets[executionID]
	if target == nil {
		return nil, nil
	}
	if target.ctx == nil {
		return uploader.ctx, target
	}
	return target.ctx, target
}

// CancelExecution 取消该 execution 的上传 context；在途 process/uploadBatch 感知取消后释放批次。
func (uploader *Uploader) CancelExecution(executionID string) {
	uploader.mu.Lock()
	target := uploader.targets[executionID]
	var cancel context.CancelFunc
	if target != nil {
		cancel = target.cancel
	}
	uploader.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Notify 提示某个 Execution 有新事件；非阻塞。
func (uploader *Uploader) Notify(executionID string) {
	uploader.mu.Lock()
	target := uploader.targets[executionID]
	uploader.mu.Unlock()
	if target == nil {
		return
	}
	select {
	case target.trigger <- struct{}{}:
	default:
	}
}

func (uploader *Uploader) startTarget(executionID string, target *uploadTarget) {
	uploader.mu.Lock()
	if target.running || uploader.closed || !uploader.started {
		uploader.mu.Unlock()
		return
	}
	target.running = true
	uploader.wait.Add(1)
	uploader.mu.Unlock()

	go func() {
		defer uploader.wait.Done()
		defer func() {
			uploader.mu.Lock()
			target.running = false
			uploader.mu.Unlock()
		}()
		uploader.runLoop(executionID, target)
	}()
}

func (uploader *Uploader) claimTokenFor(target *uploadTarget) string {
	uploader.mu.Lock()
	defer uploader.mu.Unlock()
	return target.claimToken
}

func (uploader *Uploader) runLoop(executionID string, target *uploadTarget) {
	for {
		execCtx, _ := uploader.execContextFor(executionID)
		if execCtx == nil {
			execCtx = uploader.ctx
		}
		if execCtx == nil {
			return
		}
		select {
		case <-execCtx.Done():
			return
		default:
		}
		select {
		case uploader.semaphore <- struct{}{}:
		case <-execCtx.Done():
			return
		case <-uploader.ctx.Done():
			return
		}
		if execCtx.Err() != nil {
			<-uploader.semaphore
			return
		}
		err := uploader.process(execCtx, executionID, uploader.claimTokenFor(target))
		<-uploader.semaphore

		uploader.mu.Lock()
		target.lastErr = err
		if errors.Is(err, ErrUploadAuth) || errors.Is(err, ErrUploadLeaseLost) {
			target.stopped = true
		}
		stopped := target.stopped
		uploader.mu.Unlock()

		_ = uploader.refreshSummary(executionID)
		if stopped {
			return
		}
		if execCtx.Err() != nil {
			return
		}
		select {
		case <-execCtx.Done():
			return
		case <-uploader.ctx.Done():
			return
		case <-target.trigger:
		}
	}
}

// ProcessOnce 同步处理某 Execution 的所有可处理事件，用于测试与有界 Flush。
func (uploader *Uploader) ProcessOnce(
	ctx context.Context, executionID, claimToken string,
) error {
	err := uploader.process(ctx, executionID, claimToken)
	_ = uploader.refreshSummary(executionID)
	return err
}

func (uploader *Uploader) process(ctx context.Context, executionID, claimToken string) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		kind, err := uploader.config.Store.NextPendingKind(executionID)
		if err != nil {
			return err
		}
		if kind == "" {
			return nil
		}
		// 日志可以批量；步骤与命令必须逐条上报，避免一次失败把后续事件挂在 uploading。
		limit := 1
		if kind == KindLog {
			limit = uploader.config.BatchSize
		}
		events, err := uploader.config.Store.ClaimPendingKind(executionID, kind, limit)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			continue
		}
		batch := events
		if batch[0].Attempts >= uploader.config.MaxAttempts {
			uploader.releaseBatch(executionID, batch, nil)
			return fmt.Errorf("%w: %s", ErrUploadRetryExhausted, batch[0].EventID)
		}
		if err := uploader.uploadBatch(ctx, executionID, claimToken, batch); err != nil {
			return err
		}
	}
}

func (uploader *Uploader) uploadBatch(
	ctx context.Context, executionID, claimToken string, batch []Event,
) error {
	attempt := 0
	for {
		if ctx.Err() != nil {
			uploader.releaseBatch(executionID, batch, ctx.Err())
			return ctx.Err()
		}
		err := uploader.uploadOnce(ctx, executionID, claimToken, batch)
		disposition := classifyUploadError(err, batch[0].Kind)
		switch disposition {
		case dispositionSuccess, dispositionAlreadyApplied:
			return uploader.markUploaded(executionID, batch)
		case dispositionPermanent:
			uploader.markPermanent(executionID, batch, err)
			return nil
		case dispositionAuth:
			uploader.releaseBatch(executionID, batch, err)
			return fmt.Errorf("%w: %v", ErrUploadAuth, err)
		case dispositionLease:
			uploader.releaseBatch(executionID, batch, err)
			return fmt.Errorf("%w: %v", ErrUploadLeaseLost, err)
		case dispositionCancelled:
			uploader.releaseBatch(executionID, batch, err)
			return err
		case dispositionRetry:
			attempt++
			if attempt >= uploader.config.MaxAttempts {
				uploader.releaseBatch(executionID, batch, err)
				return fmt.Errorf("%w: %v", ErrUploadRetryExhausted, err)
			}
			if sleepErr := uploader.config.Sleep(ctx,
				uploader.backoff(attempt)); sleepErr != nil {
				uploader.releaseBatch(executionID, batch, sleepErr)
				return sleepErr
			}
		}
	}
}

func (uploader *Uploader) uploadOnce(
	ctx context.Context, executionID, claimToken string, batch []Event,
) error {
	switch batch[0].Kind {
	case KindLog:
		entries := make([]client.LogEntry, 0, len(batch))
		for _, event := range batch {
			var payload LogPayload
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				return permanentEventError(event.EventID, err)
			}
			entries = append(entries, client.LogEntry{
				ClientEventID: event.EventID,
				Level:         payload.Level,
				Content:       payload.Content,
				CreatedAt:     formatHubTime(payload.CreatedAt),
			})
		}
		_, err := uploader.config.Reporter.AppendLogs(ctx, executionID, claimToken, entries)
		return err
	case KindStep:
		var payload StepPayload
		if err := json.Unmarshal(batch[0].Payload, &payload); err != nil {
			return permanentEventError(batch[0].EventID, err)
		}
		_, err := uploader.config.Reporter.UpsertStep(ctx, executionID, claimToken,
			client.StepUpdate{
				StepIndex: payload.StepIndex,
				StepName:  payload.StepName,
				Status:    payload.Status,
				Result:    payload.Result,
			})
		return err
	case KindCommand:
		var payload CommandPayload
		if err := json.Unmarshal(batch[0].Payload, &payload); err != nil {
			return permanentEventError(batch[0].EventID, err)
		}
		_, err := uploader.config.Reporter.ReportCommand(ctx, executionID, claimToken,
			client.CommandReport{
				ClientEventID: batch[0].EventID,
				Tool:          payload.Tool,
				Command:       payload.Command,
				OutputExcerpt: payload.OutputExcerpt,
				ExitCode:      payload.ExitCode,
				StartedAt:     formatHubTime(payload.StartedAt),
				FinishedAt:    formatHubTime(payload.FinishedAt),
			})
		return err
	case KindArtifact:
		return uploader.uploadArtifact(ctx, executionID, claimToken, batch[0])
	default:
		return permanentEventError(batch[0].EventID,
			fmt.Errorf("unknown event kind %q", batch[0].Kind))
	}
}

func (uploader *Uploader) uploadArtifact(
	ctx context.Context, executionID, claimToken string, event Event,
) error {
	var payload ArtifactPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return permanentEventError(event.EventID, err)
	}
	file, err := uploader.config.Store.OpenArtifact(executionID, payload.ArtifactID)
	if err != nil {
		return permanentEventError(event.EventID, err)
	}
	content, readErr := io.ReadAll(io.LimitReader(file, MaxArtifactFileBytes+1))
	file.Close()
	if readErr != nil {
		return fmt.Errorf("read local artifact: %w", readErr)
	}
	if int64(len(content)) != payload.SizeBytes {
		return permanentEventError(event.EventID, errors.New("local artifact size changed"))
	}
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != payload.SHA256 {
		return permanentEventError(event.EventID, errors.New("local artifact checksum changed"))
	}
	result, err := uploader.config.Reporter.UploadArtifact(ctx, executionID, claimToken,
		client.ArtifactUpload{
			ArtifactID:   payload.ArtifactID,
			ArtifactType: payload.ArtifactType,
			SHA256:       payload.SHA256,
			SizeBytes:    payload.SizeBytes,
			MetadataJSON: payload.MetadataJSON,
		}, bytes.NewReader(content))
	if err != nil {
		return err
	}
	if !strings.EqualFold(result.SHA256, payload.SHA256) ||
		result.SizeBytes != payload.SizeBytes {
		return permanentEventError(event.EventID,
			errors.New("hub artifact checksum does not match local result"))
	}
	return nil
}

func (uploader *Uploader) markUploaded(executionID string, batch []Event) error {
	for _, event := range batch {
		if err := uploader.config.Store.MarkUploaded(executionID, event.EventID); err != nil {
			return err
		}
	}
	return nil
}

func (uploader *Uploader) markPermanent(executionID string, batch []Event, cause error) {
	for _, event := range batch {
		_ = uploader.config.Store.MarkPermanent(executionID, event.EventID, cause)
	}
}

func (uploader *Uploader) releaseBatch(executionID string, batch []Event, cause error) {
	if cause == nil {
		cause = errors.New("upload interrupted")
	}
	for _, event := range batch {
		_ = uploader.config.Store.MarkRetry(executionID, event.EventID, cause)
	}
}

func (uploader *Uploader) backoff(attempt int) time.Duration {
	duration := uploader.config.BaseBackoff
	for index := 1; index < attempt; index++ {
		duration *= 2
		if duration >= uploader.config.MaxBackoff {
			return uploader.config.MaxBackoff
		}
	}
	if duration > uploader.config.MaxBackoff {
		return uploader.config.MaxBackoff
	}
	return duration
}

// Flush 等待已注册 Execution 的待上报事件清空；超时保留事件。
func (uploader *Uploader) Flush(ctx context.Context) error {
	uploader.mu.Lock()
	targets := make(map[string]*uploadTarget, len(uploader.targets))
	for executionID, target := range uploader.targets {
		targets[executionID] = target
	}
	uploader.mu.Unlock()

	for executionID := range targets {
		uploader.Notify(executionID)
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		pending, failed := uploader.outstanding(targets)
		if pending == 0 {
			return failed
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %d events pending", ErrUploadIncomplete, pending)
		case <-ticker.C:
		}
	}
}

func (uploader *Uploader) outstanding(targets map[string]*uploadTarget) (int, error) {
	total := 0
	for executionID, target := range targets {
		stats, err := uploader.config.Store.Stats(executionID)
		if err != nil {
			continue
		}
		total += stats.Pending + stats.Uploading
		if stats.Pending+stats.Uploading > 0 {
			uploader.Notify(executionID)
		}
		uploader.mu.Lock()
		lastErr := target.lastErr
		stopped := target.stopped
		uploader.mu.Unlock()
		if stopped && lastErr != nil {
			return total, lastErr
		}
	}
	return total, nil
}

// Close 停止后台循环并等待退出；未上报事件保留在磁盘。
func (uploader *Uploader) Close() {
	uploader.mu.Lock()
	if uploader.closed {
		uploader.mu.Unlock()
		return
	}
	uploader.closed = true
	cancel := uploader.cancel
	uploader.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	uploader.wait.Wait()
}

func (uploader *Uploader) refreshSummary(executionID string) error {
	var summary Summary
	if err := uploader.config.Store.LoadSummary(executionID, &summary); err != nil {
		return nil
	}
	stats, err := uploader.config.Store.Stats(executionID)
	if err != nil {
		return err
	}
	summary.PendingEventCount = stats.Pending + stats.Uploading
	summary.UploadFailures = stats.FailedPermanent
	summary.UploadedArtifactCount = stats.UploadedArtifacts
	return uploader.config.Store.SaveSummary(executionID, summary)
}

func classifyUploadError(err error, kind EventKind) uploadDisposition {
	if err == nil {
		return dispositionSuccess
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return dispositionCancelled
	}
	var permanent *permanentUploadError
	if errors.As(err, &permanent) {
		return dispositionPermanent
	}
	if errors.Is(err, client.ErrUnauthorized) || errors.Is(err, client.ErrForbidden) {
		return dispositionAuth
	}
	if client.IsLeaseLost(err) || client.IsCancelRequested(err) {
		return dispositionLease
	}
	if errors.Is(err, client.ErrConflict) {
		switch {
		case client.IsCode(err, "idempotency_conflict"):
			return dispositionPermanent
		case client.IsCode(err, "invalid_transition") && kind == KindStep:
			// Hub 已处于终态；重复上报不产生新步骤，按已应用处理。
			return dispositionAlreadyApplied
		case client.IsCode(err, "conflict") && kind == KindArtifact &&
			client.HasReason(err, "upload_in_progress"):
			// 上一次上传被 Hub 判定为超时未完成，稍后重传同一 artifact_id 是安全的。
			return dispositionRetry
		default:
			return dispositionPermanent
		}
	}
	if errors.Is(err, client.ErrNotFound) || errors.Is(err, client.ErrRequest) {
		return dispositionPermanent
	}
	if errors.Is(err, client.ErrServer) || errors.Is(err, client.ErrTimeout) ||
		errors.Is(err, client.ErrNetwork) {
		return dispositionRetry
	}
	return dispositionPermanent
}

// permanentUploadError 把本地数据错误标记为不可重试。
type permanentUploadError struct{ cause error }

func (permanent *permanentUploadError) Error() string { return permanent.cause.Error() }
func (permanent *permanentUploadError) Unwrap() error { return permanent.cause }

func permanentEventError(eventID string, cause error) error {
	return &permanentUploadError{cause: fmt.Errorf("event %s: %w", eventID, cause)}
}

func formatHubTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func sleepWithContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
