package event

import (
	"sync"
	"testing"
	"time"
)

func TestPublishReachesSubscribers(t *testing.T) {
	bus := NewBus(4)
	channel, cancel := bus.Subscribe()
	defer cancel()

	bus.Publish(TypeTaskCreated, map[string]string{"id": "task-1"})

	select {
	case received := <-channel:
		if received.Type != TypeTaskCreated {
			t.Fatalf("unexpected type: %s", received.Type)
		}
		payload, ok := received.Data.(map[string]string)
		if !ok || payload["id"] != "task-1" {
			t.Fatalf("unexpected data: %#v", received.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for event")
	}
}

func TestSlowSubscriberDoesNotBlockPublish(t *testing.T) {
	bus := NewBus(1)
	_, cancel := bus.Subscribe()
	defer cancel()

	// 缓冲只有 1，连续发布 10 条，多出的应当被丢弃而不是阻塞。
	done := make(chan struct{})
	go func() {
		for index := 0; index < 10; index++ {
			bus.Publish(TypeTaskLog, index)
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("publish blocked on slow subscriber")
	}

	if bus.DroppedCount() != 9 {
		t.Fatalf("expected 9 dropped events, got %d", bus.DroppedCount())
	}
}

func TestCancelRemovesSubscriber(t *testing.T) {
	bus := NewBus(4)
	_, cancel := bus.Subscribe()
	if bus.SubscriberCount() != 1 {
		t.Fatalf("expected 1 subscriber, got %d", bus.SubscriberCount())
	}

	cancel()
	if bus.SubscriberCount() != 0 {
		t.Fatalf("expected 0 subscribers, got %d", bus.SubscriberCount())
	}

	// 取消两次不应 panic（once 保护）
	cancel()
}

// 并发发布与订阅：验证「不会 panic、不会死锁、不会丢订阅者」。
//
// 原实现的问题（2026-12-08 修复）：
//
//	读者 goroutine 无条件 `<-channel` 等 10 条事件。但订阅发生在发布开始之后，
//	可能完全错过所有事件——于是永久阻塞在 channel 上，
//	整个测试要等 -timeout（默认 600s）才失败。
//
//	这是概率性的：订阅刚好赶在发布前就通过，晚了就卡死。
//	实测：单独跑 100% 通过，但在全量测试并发压力下会卡住。
//
// 修复：读者不再假设「一定能收到 N 条」，改为在限定时间内尽量消费；
// 发布结束后由主 goroutine 取消订阅，读者立即退出（不必等超时）。
func TestConcurrentPublishAndSubscribe(t *testing.T) {
	bus := NewBus(64)
	var waitGroup sync.WaitGroup

	const publishers = 8
	const eventsPerPublisher = 50
	const subscribers = 4

	subscriberReady := make(chan struct{}, subscribers)
	consumeDone := make(chan int, subscribers)
	// 订阅者句柄，用于在发布结束后统一取消
	cancels := make([]func(), 0, subscribers)
	cancelsMutex := sync.Mutex{}

	for reader := 0; reader < subscribers; reader++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			channel, cancel := bus.Subscribe()

			cancelsMutex.Lock()
			cancels = append(cancels, cancel)
			cancelsMutex.Unlock()

			subscriberReady <- struct{}{}

			consumed := 0
			deadline := time.After(5 * time.Second)
			for {
				select {
				case _, ok := <-channel:
					if !ok {
						consumeDone <- consumed
						return
					}
					consumed++
				case <-deadline:
					consumeDone <- consumed
					return
				}
			}
		}()
	}

	// 等所有订阅者注册完成再开始发布，避免「错过全部事件」
	for reader := 0; reader < subscribers; reader++ {
		<-subscriberReady
	}

	var publisherGroup sync.WaitGroup
	for worker := 0; worker < publishers; worker++ {
		publisherGroup.Add(1)
		go func(workerIndex int) {
			defer publisherGroup.Done()
			for index := 0; index < eventsPerPublisher; index++ {
				bus.Publish(TypeTaskLog, workerIndex)
			}
		}(worker)
	}
	publisherGroup.Wait()

	// 发布完成后取消订阅，让读者立即退出
	cancelsMutex.Lock()
	for _, cancel := range cancels {
		cancel()
	}
	cancelsMutex.Unlock()

	waitGroup.Wait()

	totalConsumed := 0
	for reader := 0; reader < subscribers; reader++ {
		totalConsumed += <-consumeDone
	}
	if totalConsumed == 0 {
		t.Fatal("no subscriber received any event; publish/subscribe wiring is broken")
	}
	t.Logf("共消费 %d 条事件（%d 个发布者 × %d 条）", totalConsumed, publishers, eventsPerPublisher)

	if remaining := bus.SubscriberCount(); remaining != 0 {
		t.Errorf("expected 0 subscribers after cancel, got %d", remaining)
	}
}
