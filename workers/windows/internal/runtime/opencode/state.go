package opencode

import "fmt"

// State 是 Runner 生命周期状态。
type State string

const (
	StateCreated     State = "created"
	StateStarting    State = "starting"
	StateRunning     State = "running"
	StateCancelling  State = "cancelling"
	StateSucceeded   State = "succeeded"
	StateFailed      State = "failed"
	StateCancelled   State = "cancelled"
	StateTimedOut    State = "timed_out"
	StateQuarantined State = "quarantined"
)

var stateTransitions = map[State]map[State]struct{}{
	StateCreated:    {StateStarting: {}, StateFailed: {}},
	StateStarting:   {StateRunning: {}, StateFailed: {}, StateCancelled: {}, StateTimedOut: {}},
	StateRunning:    {StateCancelling: {}, StateSucceeded: {}, StateFailed: {}, StateCancelled: {}, StateTimedOut: {}},
	StateCancelling: {StateCancelled: {}, StateTimedOut: {}, StateFailed: {}, StateQuarantined: {}},
}

// ValidateTransition 校验状态转换；终态不可再转换。
func ValidateTransition(from, to State) error {
	if allowed, ok := stateTransitions[from]; ok {
		if _, exists := allowed[to]; exists {
			return nil
		}
	}
	return fmt.Errorf("invalid runtime state transition %s -> %s", from, to)
}

// Terminal 判断是否终态。
func (state State) Terminal() bool {
	switch state {
	case StateSucceeded, StateFailed, StateCancelled, StateTimedOut, StateQuarantined:
		return true
	}
	return false
}
