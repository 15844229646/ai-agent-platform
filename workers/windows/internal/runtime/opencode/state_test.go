package opencode

import "testing"

func TestStateTransitions(t *testing.T) {
	valid := [][2]State{
		{StateCreated, StateStarting},
		{StateStarting, StateRunning},
		{StateRunning, StateCancelling},
		{StateRunning, StateSucceeded},
		{StateRunning, StateFailed},
		{StateCancelling, StateCancelled},
		{StateCancelling, StateTimedOut},
	}
	for _, transition := range valid {
		if err := ValidateTransition(transition[0], transition[1]); err != nil {
			t.Errorf("%s -> %s: %v", transition[0], transition[1], err)
		}
	}
	invalid := [][2]State{
		{StateCreated, StateRunning},
		{StateSucceeded, StateRunning},
		{StateCancelled, StateRunning},
		{StateTimedOut, StateCancelling},
		{StateFailed, StateSucceeded},
	}
	for _, transition := range invalid {
		if err := ValidateTransition(transition[0], transition[1]); err == nil {
			t.Errorf("%s -> %s should be invalid", transition[0], transition[1])
		}
	}
	if !StateSucceeded.Terminal() || !StateCancelled.Terminal() || !StateFailed.Terminal() {
		t.Error("terminal states not detected")
	}
	if StateRunning.Terminal() || StateStarting.Terminal() {
		t.Error("non-terminal state reported as terminal")
	}
}
