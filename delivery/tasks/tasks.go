// Package tasks runs the work a handler starts that must not run inside its message's transaction: a sync to
// another store, a slow answer, a cache refresh. Inside an inbox InTx message a task starts once the message
// committed, and never after a rollback; it gets the message's values on a context that the process context
// ends, not the message's; the shutdown drains the running tasks before it cancels the process context.
package tasks

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/billz-2/packages/delivery/inbox"
	"github.com/billz-2/packages/delivery/shutdown"
)

// Logger is satisfied by *slog.Logger; args are key-value pairs.
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Metrics receives what a Runner counts. tasksprom implements it with Prometheus.
type Metrics interface {
	Started()
	// Panicked counts a task whose panic was recovered.
	Panicked()
	// Refused counts a task that came after the drain and did not run.
	Refused()
	// Abandoned counts the tasks still running at the end of the drain.
	Abandoned(n int)
}

type noMetrics struct{}

func (noMetrics) Started()      {}
func (noMetrics) Panicked()     {}
func (noMetrics) Refused()      {}
func (noMetrics) Abandoned(int) {}

type Option func(*Runner)

// WithLogger sets the logger of panics, refusals and the drain; default slog.Default().
func WithLogger(log Logger) Option {
	return func(r *Runner) {
		if log != nil {
			r.log = log
		}
	}
}

func WithMetrics(m Metrics) Option {
	return func(r *Runner) {
		if m != nil {
			r.metrics = m
		}
	}
}

// WithDetach drops from a task's context what the service keeps there of the message's transaction, such as
// a pool joined to it: the transaction is over when the task runs. The inbox's own values are dropped anyway.
func WithDetach(detach func(ctx context.Context) context.Context) Option {
	return func(r *Runner) {
		if detach != nil {
			r.detach = detach
		}
	}
}

// Runner runs post-commit tasks, each on a goroutine of its own, and counts them for the drain.
type Runner struct {
	process context.Context
	log     Logger
	metrics Metrics
	detach  func(ctx context.Context) context.Context

	// held for reading while a task is counted, so that no task starts unseen once Drain decided
	mu      sync.RWMutex
	drained bool
	tasks   shutdown.Tasks
}

// New returns a Runner whose tasks end with process: the root context that the shutdown cancels after the
// drain.
func New(process context.Context, opts ...Option) *Runner {
	if process == nil {
		panic("tasks: New needs the process context")
	}

	r := &Runner{
		process: process,
		log:     slog.Default(),
		metrics: noMetrics{},
		detach:  func(ctx context.Context) context.Context { return ctx },
	}
	for _, opt := range opts {
		opt(r)
	}
	r.tasks.OnPanic = func(v any, stack []byte) {
		r.metrics.Panicked()
		r.log.Error("tasks: a task panicked", "panic", fmt.Sprint(v), "stack", string(stack))
	}

	return r
}

// AfterCommit runs fn on a goroutine of its own once the InTx message in ctx committed, and never if it rolls
// back; outside such a message it runs fn now. fn gets inbox.TaskContext(process, ctx): the values of ctx,
// the end of the process. fn runs after the handler returned: take what it needs before AfterCommit, into
// variables the handler no longer changes.
func (r *Runner) AfterCommit(ctx context.Context, fn func(ctx context.Context)) {
	taskCtx := r.taskContext(ctx)
	start := func() { r.start(taskCtx, fn) }
	if !inbox.AfterCommit(ctx, start) {
		start()
	}
}

// Go runs fn now on a goroutine of its own, also inside an InTx message, with the context AfterCommit gives:
// for work that does not depend on the message's commit.
func (r *Runner) Go(ctx context.Context, fn func(ctx context.Context)) {
	r.start(r.taskContext(ctx), fn)
}

func (r *Runner) taskContext(ctx context.Context) context.Context {
	return inbox.TaskContext(r.process, r.detach(ctx))
}

func (r *Runner) start(ctx context.Context, fn func(ctx context.Context)) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r.drained {
		r.metrics.Refused()
		r.log.Error("tasks: a task was not started: the runner is drained, the service is shutting down")

		return
	}
	r.metrics.Started()
	r.tasks.Go(func() { fn(ctx) })
}

// Drain waits until no task runs or ctx ends, and returns the number of tasks still running. From then on the
// Runner refuses new tasks; a task that a running task starts during the drain is still taken and waited for.
// The tasks left go on until the process context ends.
func (r *Runner) Drain(ctx context.Context) (abandoned int) {
	r.tasks.Drain(ctx)

	r.mu.Lock()
	r.drained = true
	left := r.tasks.Running()
	r.mu.Unlock()

	if left > 0 {
		r.metrics.Abandoned(left)
		r.log.Warn("tasks: still running at the end of the drain, the cancel of the process context ends them",
			"left", left)
	}

	return left
}

// Running is the number of tasks running now.
func (r *Runner) Running() int {
	return r.tasks.Running()
}

// DrainStep is the shutdown step of the drain: after the consumers stopped, before the process context is
// cancelled.
func (r *Runner) DrainStep(name string, budget time.Duration) shutdown.Step {
	return shutdown.Step{Name: name, Budget: budget, Run: func(ctx context.Context) error {
		if left := r.Drain(ctx); left > 0 {
			return fmt.Errorf("%d tasks still running", left)
		}

		return nil
	}}
}
