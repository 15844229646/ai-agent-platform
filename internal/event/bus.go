// Package event 提供进程内事件总线，供 WebSocket 向控制台广播。
//
// 设计取舍（见 docs/architecture.md 3.3）：
//   - 事件不持久化，客户端断线后靠 REST 拉当前状态补齐
//   - 订阅者缓冲区满时丢弃事件并计数，绝不阻塞业务写入
package event

import (
	"sync"
	"sync/atomic"
	"time"
)

// Type 是事件类型，与 docs/api-design.md 第 6 节的 WS 消息类型对齐。
type Type string

const (
	TypeSnapshot       Type = "snapshot"
	TypeTaskCreated    Type = "task.created"
	TypeTaskUpdated    Type = "task.updated"
	TypeTaskLog        Type = "task.log"
	TypeTaskStep       Type = "task.step"
	TypeAgentUpdated   Type = "agent.updated"
	TypeApprovalCreate Type = "approval.created"
	TypeSystemNotice   Type = "system.notice"
)

// Event 是总线上的消息。
type Event struct {
	Type Type   `json:"type"`
	Time string `json:"ts"`
	Data any    `json:"data"`
}

// Bus 是多播事件总线。每个订阅者一个带缓冲 channel。
type Bus struct {
	mutex       sync.RWMutex
	subscribers map[uint64]chan Event
	nextID      atomic.Uint64
	dropped     atomic.Int64
	bufferSize  int
}

// NewBus 创建总线。bufferSize 是每个订阅者的缓冲深度。
func NewBus(bufferSize int) *Bus {
	if bufferSize <= 0 {
		bufferSize = 256
	}
	return &Bus{
		subscribers: make(map[uint64]chan Event),
		bufferSize:  bufferSize,
	}
}

// Subscribe 注册订阅者，返回 channel 与取消函数。
// 调用方必须执行取消函数，否则 channel 泄漏。
func (bus *Bus) Subscribe() (<-chan Event, func()) {
	channel := make(chan Event, bus.bufferSize)
	subscriberID := bus.nextID.Add(1)

	bus.mutex.Lock()
	bus.subscribers[subscriberID] = channel
	bus.mutex.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			bus.mutex.Lock()
			delete(bus.subscribers, subscriberID)
			bus.mutex.Unlock()
			close(channel)
		})
	}
	return channel, cancel
}

// Publish 向所有订阅者广播。
// 订阅者 channel 满时丢弃该订阅者的这条事件并累加计数，不阻塞发布方。
func (bus *Bus) Publish(eventType Type, data any) {
	message := Event{
		Type: eventType,
		Time: time.Now().UTC().Format(time.RFC3339Nano),
		Data: data,
	}

	bus.mutex.RLock()
	defer bus.mutex.RUnlock()

	for _, channel := range bus.subscribers {
		select {
		case channel <- message:
		default:
			bus.dropped.Add(1)
		}
	}
}

// SubscriberCount 返回当前订阅者数量。
func (bus *Bus) SubscriberCount() int {
	bus.mutex.RLock()
	defer bus.mutex.RUnlock()
	return len(bus.subscribers)
}

// DroppedCount 返回因缓冲满被丢弃的事件总数，用于健康检查告警。
func (bus *Bus) DroppedCount() int64 {
	return bus.dropped.Load()
}
