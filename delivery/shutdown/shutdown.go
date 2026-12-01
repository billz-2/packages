package shutdown

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Logger is satisfied by *slog.Logger; args are key-value pairs.
type Logger interface {
	Info(msg string, args ...any)
	Error(msg string, args ...any)
}

type Step struct {
	Name string
	// Budget is how long Run may take, counted from the step's start; 0 runs it inline, without a deadline.
	Budget time.Duration
	Run    func(ctx context.Context) error
}

// Overrun is how long Run waits for a step past its budget before it goes on without it.
const Overrun = 200 * time.Millisecond

// Func is a step without a budget, such as the cancel of the root context.
func Func(name string, f func()) Step {
	return Step{Name: name, Run: func(context.Context) error {
		f()

		return nil
	}}
}

// Delay is a step that lasts its whole budget, such as the wait after SIGTERM while the load balancer takes the
// pod out: the HTTP server goes on serving meanwhile. A delay of 0 or less is a step that does nothing.
func Delay(name string, d time.Duration) Step {
	if d <= 0 {
		// Run runs a step without a budget on a context that never ends
		return Func(name, func() {})
	}

	return Step{Name: name, Budget: d, Run: func(ctx context.Context) error {
		<-ctx.Done()

		return nil
	}}
}

// Together runs the stops at once on the step's context and joins their errors, for parts that stop in
// parallel within one budget, such as the consumers and the inbox worker.
func Together(stops ...func(ctx context.Context) error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		errs := make([]error, len(stops))
		var wg sync.WaitGroup
		for i, stop := range stops {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = stop(ctx)
			}()
		}
		wg.Wait()

		return errors.Join(errs...)
	}
}

// Worst is the longest the steps can take: the pod's grace period must cover it.
func Worst(steps ...Step) time.Duration {
	var worst time.Duration
	for _, step := range steps {
		if step.Budget > 0 {
			worst += step.Budget + Overrun
		}
	}

	return worst
}

// Run runs the steps in order, each on a context of its own that ends at its budget. A step still running
// Overrun after its budget is logged and left behind, and the next one runs.
func Run(log Logger, steps ...Step) {
	for _, step := range steps {
		if step.Budget <= 0 {
			if err := step.Run(context.Background()); err != nil {
				log.Error("shutdown: "+step.Name, "error", err)
			}

			continue
		}
		runStep(log, step)
	}
}

func runStep(log Logger, step Step) {
	ctx, cancel := context.WithTimeout(context.Background(), step.Budget)
	defer cancel()

	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- step.Run(ctx) }()

	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		select {
		case err = <-done:
		case <-time.After(Overrun):
			err = fmt.Errorf("did not end within its budget of %s", step.Budget)
		}
	}

	took := time.Since(start).Round(time.Millisecond).String()
	if err != nil {
		log.Error("shutdown: "+step.Name, "error", err, "took", took)

		return
	}
	log.Info("shutdown: "+step.Name+" done", "took", took)
}

func (t *Tasks) DrainStep(name string, budget time.Duration) Step {
	return Step{Name: name, Budget: budget, Run: func(ctx context.Context) error {
		if left := t.Drain(ctx); left > 0 {
			return fmt.Errorf("%d background tasks still running", left)
		}

		return nil
	}}
}
