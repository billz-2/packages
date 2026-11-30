package shutdown //nolint:testpackage // waits on the count of Tasks

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// waitRunning is for tasks started by tasks: Go counts its own before it returns.
func waitRunning(t *testing.T, tasks *Tasks, n int) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for {
		got := tasks.Running()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("running tasks: %d, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDrain_WaitsForTheRunningTasks(t *testing.T) {
	var tasks Tasks
	release := make(chan struct{})
	finished := make(chan struct{})
	tasks.Go(func() {
		<-release
		close(finished)
	})

	drained := make(chan int)
	go func() { drained <- tasks.Drain(context.Background()) }()

	select {
	case <-drained:
		t.Fatal("Drain returned while a task runs")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if left := <-drained; left != 0 {
		t.Fatalf("Drain left %d tasks, want 0", left)
	}
	select {
	case <-finished:
	default:
		t.Fatal("Drain returned before the task finished")
	}
}

func TestDrain_WaitsForTasksStartedByTasks(t *testing.T) {
	var tasks Tasks
	release := make(chan struct{})
	childDone := make(chan struct{})
	tasks.Go(func() {
		tasks.Go(func() {
			<-release
			close(childDone)
		})
	})
	waitRunning(t, &tasks, 1) // the parent ended, the child runs

	drained := make(chan int)
	go func() { drained <- tasks.Drain(context.Background()) }()
	select {
	case <-drained:
		t.Fatal("Drain returned while the child task runs")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if left := <-drained; left != 0 {
		t.Fatalf("Drain left %d tasks, want 0", left)
	}
	<-childDone
}

func TestDrain_StopsAtItsDeadlineAndReportsTheRest(t *testing.T) {
	var abandoned []string
	tasks := Tasks{OnAbandoned: func(reason string, n int) { abandoned = append(abandoned, fmt.Sprint(reason, n)) }}
	release := make(chan struct{})
	defer close(release)
	for range 2 {
		tasks.Go(func() { <-release })
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	if left := tasks.Drain(ctx); left != 2 {
		t.Fatalf("Drain left %d tasks, want 2", left)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Drain took %s past its deadline of 50ms", elapsed)
	}
	if !slices.Equal(abandoned, []string{"drain_timeout2"}) {
		t.Fatalf("abandoned: %v, want the 2 tasks as drain_timeout", abandoned)
	}
}

func TestGo_RecoversAPanic(t *testing.T) {
	var (
		mu        sync.Mutex
		abandoned []string
		panicked  any
		stack     []byte
	)
	tasks := Tasks{
		OnAbandoned: func(reason string, n int) {
			mu.Lock()
			defer mu.Unlock()
			abandoned = append(abandoned, fmt.Sprint(reason, n))
		},
		OnPanic: func(v any, s []byte) {
			mu.Lock()
			defer mu.Unlock()
			panicked, stack = v, s
		},
	}
	tasks.Go(func() { panic("boom") })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if left := tasks.Drain(ctx); left != 0 {
		t.Fatalf("Drain left %d tasks after a panic, want 0", left)
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(abandoned, []string{"panic1"}) || panicked != "boom" ||
		!strings.Contains(string(stack), "TestGo_") {
		t.Fatalf("abandoned %v, panic %v, stack %q", abandoned, panicked, stack)
	}
}

// A Drain right after Go (the shutdown right after the last handler started a task) must see it.
func TestGo_CountsTheTaskBeforeItReturns(t *testing.T) {
	var tasks Tasks
	release := make(chan struct{})
	defer close(release)

	for i := range 200 {
		tasks.Go(func() { <-release })

		if n := tasks.Running(); n != i+1 {
			t.Fatalf("after %d calls of Go %d tasks are counted", i+1, n)
		}
	}
}
