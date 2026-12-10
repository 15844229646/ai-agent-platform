package execution

import (
	"context"
	"time"
)

// RunSweepOnceForTest 同步执行一轮 sweep（仅测试构建可见）。
// 本文件是 Go 约定的 export_test.go：符号只在测试二进制中存在，
// 生产构建不包含该方法，从而不扩大生产公开 API。外部测试包通过它驱动单轮扫描。
func (service *Service) RunSweepOnceForTest(ctx context.Context) {
	service.sweepOnce(ctx, SweepOptions{
		Interval:    defaultSweepInterval,
		BatchLimit:  100,
		CancelGrace: time.Minute,
	})
}
