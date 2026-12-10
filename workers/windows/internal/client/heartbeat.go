package client

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// HeartbeatOptions 是心跳循环参数。
type HeartbeatOptions struct {
	Interval       time.Duration
	Version        string
	Runtime        string
	RuntimeVersion string
	Logger         *slog.Logger
	OnSuccess      func(time.Time)
}

// HeartbeatRunner 保证同一 Client 最多一个心跳循环。
type HeartbeatRunner struct {
	client  *Client
	options HeartbeatOptions

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

// NewHeartbeatRunner 创建心跳循环。
func NewHeartbeatRunner(client *Client, options HeartbeatOptions) *HeartbeatRunner {
	if options.Interval <= 0 {
		options.Interval = 10 * time.Second
	}
	return &HeartbeatRunner{client: client, options: options}
}

// Start 启动唯一的心跳 goroutine；重复启动返回 ErrHeartbeatRunning。
func (runner *HeartbeatRunner) Start(parent context.Context) error {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if runner.running {
		return ErrHeartbeatRunning
	}
	ctx, cancel := context.WithCancel(parent)
	runner.running = true
	runner.cancel = cancel
	runner.done = make(chan struct{})
	runner.err = nil
	done := runner.done
	go func() {
		defer close(done)
		runner.loop(ctx)
	}()
	return nil
}

// Stop 停止循环并等待 goroutine 退出；可重复调用。
func (runner *HeartbeatRunner) Stop() {
	runner.mu.Lock()
	cancel := runner.cancel
	done := runner.done
	runner.running = false
	runner.cancel = nil
	runner.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Wait 等待循环结束，返回终止原因。
func (runner *HeartbeatRunner) Wait() error {
	runner.mu.Lock()
	done := runner.done
	runner.mu.Unlock()
	if done == nil {
		return nil
	}
	<-done
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.err
}

// Done 返回循环结束信号。
func (runner *HeartbeatRunner) Done() <-chan struct{} {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.done
}

func (runner *HeartbeatRunner) loop(ctx context.Context) {
	if !runner.send(ctx) {
		return
	}
	ticker := time.NewTicker(runner.options.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !runner.send(ctx) {
				return
			}
		}
	}
}

func (runner *HeartbeatRunner) send(ctx context.Context) bool {
	timeout := runner.options.Interval
	if timeout < time.Second {
		timeout = time.Second
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := runner.client.Heartbeat(requestCtx,
		runner.options.Version, runner.options.Runtime, runner.options.RuntimeVersion)
	if err == nil {
		if runner.options.OnSuccess != nil {
			runner.options.OnSuccess(result.ServerTime)
		}
		return true
	}
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrForbidden) {
		// Token 失效/Worker 被禁用：停止心跳，交给调用方提示重新配对。
		runner.mu.Lock()
		runner.err = err
		runner.mu.Unlock()
		return false
	}
	if runner.options.Logger != nil {
		runner.options.Logger.Warn("heartbeat failed", "error", err)
	}
	return true
}
