package shutdown_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billz-2/packages/delivery/shutdown"
)

var testLog = slog.New(slog.NewTextHandler(io.Discard, nil))

type stepRecorder struct {
	mu    sync.Mutex
	steps []string
}

func (r *stepRecorder) add(step string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = append(r.steps, step)
}

func (r *stepRecorder) step(name string, budget time.Duration) shutdown.Step {
	return shutdown.Step{Name: name, Budget: budget, Run: func(context.Context) error {
		r.add(name)

		return nil
	}}
}

func TestRun_EachStepHasItsOwnBudget(t *testing.T) {
	var left time.Duration
	shutdown.Run(testLog,
		shutdown.Step{Name: "http", Budget: 100 * time.Millisecond, Run: func(ctx context.Context) error {
			<-ctx.Done()

			return ctx.Err()
		}},
		shutdown.Step{Name: "consumers", Budget: 300 * time.Millisecond, Run: func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			left = time.Until(deadline)

			return nil
		}},
	)

	if left < 250*time.Millisecond {
		t.Fatalf("the consumers step started with %s of its 300ms budget", left)
	}
}

func TestRun_GoesOnPastAStuckStep(t *testing.T) {
	rec := &stepRecorder{}
	stuck := make(chan struct{})
	defer close(stuck)

	done := make(chan struct{})
	go func() {
		shutdown.Run(testLog,
			shutdown.Step{Name: "http", Budget: 50 * time.Millisecond, Run: func(context.Context) error {
				<-stuck

				return nil
			}},
			rec.step("consumers", time.Second),
			shutdown.Func("cancel", func() { rec.add("cancel") }),
			rec.step("kafka", time.Second),
		)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the shutdown waited for a stuck step")
	}

	if want := []string{"consumers", "cancel", "kafka"}; !slices.Equal(rec.steps, want) {
		t.Fatalf("steps: %v, want %v", rec.steps, want)
	}
}

func TestWorst(t *testing.T) {
	steps := []shutdown.Step{
		{Name: "a", Budget: 10 * time.Second},
		shutdown.Func("cancel", func() {}),
		{Name: "b", Budget: 6 * time.Second},
	}
	if got, want := shutdown.Worst(steps...), 16*time.Second+2*shutdown.Overrun; got != want {
		t.Fatalf("Worst = %s, want %s", got, want)
	}
}

func TestDrainStep(t *testing.T) {
	var tasks shutdown.Tasks
	release := make(chan struct{})
	defer close(release)
	tasks.Go(func() { <-release })

	step := tasks.DrainStep("background tasks", 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), step.Budget)
	defer cancel()
	if err := step.Run(ctx); err == nil {
		t.Fatal("the step reports no task left while one runs")
	}
}

func TestTogether_RunsTheStopsAtOnceAndJoinsTheirErrors(t *testing.T) {
	failed := errors.New("failed")
	slow := func(err error) func(context.Context) error {
		return func(context.Context) error {
			time.Sleep(100 * time.Millisecond)

			return err
		}
	}

	start := time.Now()
	err := shutdown.Together(slow(nil), slow(failed), slow(nil))(context.Background())
	if !errors.Is(err, failed) {
		t.Fatalf("Together returned %v, want the failed stop's error", err)
	}
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Fatalf("Together took %s: the stops ran one after another", took)
	}
}

func TestDelay_LastsItsBudget(t *testing.T) {
	start := time.Now()
	shutdown.Run(testLog, shutdown.Delay("http drain delay", 100*time.Millisecond))
	if took := time.Since(start); took < 100*time.Millisecond || took > 100*time.Millisecond+shutdown.Overrun {
		t.Fatalf("the delay took %s, want its budget of 100ms", took)
	}
}

func TestDelay_OfZeroOrLessIsNoWait(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		done := make(chan struct{})
		go func() {
			shutdown.Run(testLog, shutdown.Delay("http drain delay", d))
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("a delay of %s blocks the shutdown", d)
		}
	}
}
