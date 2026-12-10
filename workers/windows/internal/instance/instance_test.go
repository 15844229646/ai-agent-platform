package instance

import (
	"errors"
	"sync"
	"testing"
)

func TestAcquireIsExclusive(t *testing.T) {
	first, err := Acquire("worker-instance-test")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := Acquire("worker-instance-test"); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second acquire = %v, want ErrAlreadyRunning", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	second, err := Acquire("worker-instance-test")
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	second.Release()
	second.Release() // 可重复调用
}

func TestAcquireDifferentNames(t *testing.T) {
	first, err := Acquire("worker-a")
	if err != nil {
		t.Fatalf("acquire a: %v", err)
	}
	defer first.Release()
	second, err := Acquire("worker-b")
	if err != nil {
		t.Fatalf("acquire b: %v", err)
	}
	second.Release()
}

func TestConcurrentAcquireOnlyOneWins(t *testing.T) {
	var waitGroup sync.WaitGroup
	locks := make([]*Lock, 8)
	errs := make([]error, 8)
	for index := 0; index < 8; index++ {
		waitGroup.Add(1)
		go func(slot int) {
			defer waitGroup.Done()
			locks[slot], errs[slot] = Acquire("worker-concurrent")
		}(index)
	}
	waitGroup.Wait()

	successes := 0
	for index, err := range errs {
		if err == nil {
			successes++
			locks[index].Release()
		} else if !errors.Is(err, ErrAlreadyRunning) {
			t.Errorf("acquire %d = %v", index, err)
		}
	}
	if successes != 1 {
		t.Fatalf("successes = %d, want 1", successes)
	}
}
