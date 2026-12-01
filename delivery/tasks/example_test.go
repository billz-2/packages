package tasks_test

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/billz-2/packages/delivery/tasks"
)

type stocktaking struct {
	ID    string
	Items []string
}

func syncItems(_ context.Context, id string, items []string) {
	_, _ = fmt.Fprintln(os.Stdout, "sync", id, items)
}

// A handler takes what its task needs before scheduling it: the task runs after the handler returned, and the
// handler goes on changing its request.
func ExampleRunner_AfterCommit() {
	process, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := tasks.New(process)

	handle := func(ctx context.Context, req *stocktaking) {
		id, items := req.ID, slices.Clone(req.Items) // taken now
		runner.AfterCommit(ctx, func(ctx context.Context) { syncItems(ctx, id, items) })

		req.Items = nil // the answer carries no items
	}
	handle(context.Background(), &stocktaking{ID: "st-1", Items: []string{"a", "b"}})

	runner.Drain(context.Background())
	// Output: sync st-1 [a b]
}

//nolint:testableexamples // the wrong way, for the README; it would race with the handler if it ran
func ExampleRunner_AfterCommit_capturedLater() {
	runner := tasks.New(context.Background())

	handle := func(ctx context.Context, req *stocktaking) {
		runner.AfterCommit(ctx, func(ctx context.Context) {
			syncItems(ctx, req.ID, req.Items) // WRONG: reads req.Items after the commit; the handler set it to nil
		})

		req.Items = nil
	}
	handle(context.Background(), &stocktaking{ID: "st-1", Items: []string{"a", "b"}})
}
