// Package shutdown stops a service in steps, each with a budget of its own, and counts its background
// goroutines so that a step can wait for them. It imports nothing of the service that uses it.
package shutdown

import (
	"context"
	"runtime/debug"
	"sync"
)

// Tasks counts background goroutines. The zero value is ready to use.
type Tasks struct {
	// OnAbandoned is told of tasks that did not finish: "panic" (recovered) or "drain_timeout" (still running
	// when Drain gave up).
	OnAbandoned func(reason string, n int)
	OnPanic     func(v any, stack []byte)

	mu   sync.Mutex
	n    int
	idle chan struct{} // closed when n went back to 0; a new one when n leaves 0
}

// Go runs task in a goroutine. It is counted before Go returns, so Drain also waits for a task that a running
// task starts. A panic in it is recovered.
func (t *Tasks) Go(task func()) {
	t.add()
	go func() {
		defer t.done()
		defer t.recoverTask()
		task()
	}()
}

// Drain waits until no task runs or ctx is done, and returns the number still running.
func (t *Tasks) Drain(ctx context.Context) int {
	left := t.wait(ctx)
	if left > 0 && t.OnAbandoned != nil {
		t.OnAbandoned("drain_timeout", left)
	}

	return left
}

func (t *Tasks) Running() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.n
}

func (t *Tasks) recoverTask() {
	v := recover()
	if v == nil {
		return
	}

	if t.OnAbandoned != nil {
		t.OnAbandoned("panic", 1)
	}
	if t.OnPanic != nil {
		t.OnPanic(v, debug.Stack())
	}
}

// The count is not a sync.WaitGroup: tasks start tasks, and an Add from zero racing with Wait is a misuse.
func (t *Tasks) add() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.n == 0 {
		t.idle = make(chan struct{})
	}
	t.n++
}

func (t *Tasks) done() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.n--
	if t.n == 0 {
		close(t.idle)
	}
}

func (t *Tasks) wait(ctx context.Context) int {
	for {
		t.mu.Lock()
		n, idle := t.n, t.idle
		t.mu.Unlock()

		if n == 0 {
			return 0
		}

		select {
		case <-idle:
		case <-ctx.Done():
			return t.Running()
		}
	}
}
