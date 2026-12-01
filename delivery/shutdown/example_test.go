package shutdown_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/billz-2/packages/delivery/shutdown"
)

// The standard order of a service on the outbox and the inbox. Each stop here prints its name; a service passes
// its own (see the wiring in the module's example_test.go).
func ExampleRun() {
	stop := func(name string) func(context.Context) error {
		return func(context.Context) error {
			fmt.Println(name)

			return nil
		}
	}
	var tasks shutdown.Tasks
	_, cancel := context.WithCancel(context.Background())

	steps := []shutdown.Step{
		// keep serving while the load balancer takes the pod out (5 s in production)
		shutdown.Delay("http drain delay", 10*time.Millisecond),
		{Name: "http server", Budget: 10 * time.Second, Run: stop("http server")},
		// no new message; the running ones commit and their offsets are marked
		{Name: "consumers and inbox worker", Budget: 20 * time.Second,
			Run: shutdown.Together(stop("consumers and inbox worker"))},
		// the process context is still alive: the tasks' writes reach the outbox
		tasks.DrainStep("post-commit tasks", 8*time.Second),
		// ends the tasks the drain left, before the relay and the pools close
		shutdown.Func("cancel the process context", func() {
			cancel()
			fmt.Println("cancel the process context")
		}),
		// the relay sends what the steps before wrote
		{Name: "outbox relay and kafka clients", Budget: 6 * time.Second, Run: stop("outbox relay and kafka clients")},
		{Name: "database pools", Budget: 2 * time.Second, Run: stop("database pools")},
	}
	fmt.Println("worst case:", shutdown.Worst(steps...)) // terminationGracePeriodSeconds must cover it
	shutdown.Run(slog.New(slog.NewTextHandler(io.Discard, nil)), steps...)

	// Output:
	// worst case: 47.21s
	// http server
	// consumers and inbox worker
	// cancel the process context
	// outbox relay and kafka clients
	// database pools
}
