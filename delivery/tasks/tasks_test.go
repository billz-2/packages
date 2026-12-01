package tasks_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/billz-2/packages/delivery/inbox"
	"github.com/billz-2/packages/delivery/shutdown"
	"github.com/billz-2/packages/delivery/tasks"
)

type traceKey struct{}

type joinKey struct{}

type logLine struct {
	level, msg string
	args       []any
}

type recordingLog struct {
	mu    sync.Mutex
	lines []logLine
}

func (l *recordingLog) add(level, msg string, args []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, logLine{level: level, msg: msg, args: args})
}

func (l *recordingLog) Info(msg string, args ...any)  { l.add("info", msg, args) }
func (l *recordingLog) Warn(msg string, args ...any)  { l.add("warn", msg, args) }
func (l *recordingLog) Error(msg string, args ...any) { l.add("error", msg, args) }

func (l *recordingLog) find(level, part string) *logLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.lines {
		if l.lines[i].level == level && strings.Contains(l.lines[i].msg, part) {
			return &l.lines[i]
		}
	}

	return nil
}

type countingMetrics struct {
	mu                                    sync.Mutex
	started, panicked, refused, abandoned int
}

func (m *countingMetrics) Started()  { m.inc(&m.started, 1) }
func (m *countingMetrics) Panicked() { m.inc(&m.panicked, 1) }
func (m *countingMetrics) Refused()  { m.inc(&m.refused, 1) }

func (m *countingMetrics) Abandoned(n int) { m.inc(&m.abandoned, n) }

func (m *countingMetrics) inc(c *int, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	*c += n
}

func (m *countingMetrics) get() [4]int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return [4]int{m.started, m.panicked, m.refused, m.abandoned}
}

// inboxDB is a scratch schema of INBOX_TEST_POSTGRES_DSN with the inbox table and a table of effects.
func inboxDB(t *testing.T) (*sql.DB, *inbox.Inbox) {
	t.Helper()
	url := os.Getenv("INBOX_TEST_POSTGRES_DSN")
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("no PostgreSQL in CI: INBOX_TEST_POSTGRES_DSN is not set")
		}
		t.Skip("no PostgreSQL: set INBOX_TEST_POSTGRES_DSN")
	}
	admin, err := sql.Open("postgres", url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	schema := "tasks_test_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	db, err := sql.Open("postgres", url+sep+"search_path="+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	up, _, err := inbox.Migration(inbox.Options{})
	require.NoError(t, err)
	_, err = db.Exec(up + `; CREATE TABLE effects (note TEXT NOT NULL)`)
	require.NoError(t, err)
	in, err := inbox.New(db, inbox.Options{Service: "tasks_test", Logger: &recordingLog{},
		LockKey: int64(uuid.New().ID())})
	require.NoError(t, err)

	return db, in
}

func beginOn(db *sql.DB) inbox.TxStart {
	return func(ctx context.Context) (*sql.Tx, func(), error) {
		tx, err := db.BeginTx(ctx, nil)

		return tx, nil, err
	}
}

func message(topic, id string) *inbox.Message {
	return &inbox.Message{Topic: topic, ID: id, Value: []byte("v")}
}

// DEV-17528, the first class: a task of a rolled-back attempt must not run, a committed one's task must see
// the commit.
func TestAfterCommit_InATxMessageRunsOnlyAfterItsCommit(t *testing.T) {
	db, in := inboxDB(t)
	runner := tasks.New(context.Background())

	type seen struct {
		attempt   int
		committed bool
		tx        bool
	}
	got := make(chan seen, 4)
	attempt := 0
	f := in.InTx("t", beginOn(db), func(ctx context.Context, _ *inbox.Message) error {
		attempt++
		tx, _ := inbox.Tx(ctx)
		if _, err := tx.ExecContext(ctx, `INSERT INTO effects VALUES ($1)`, strconv.Itoa(attempt)); err != nil {
			return err
		}
		n := attempt // taken before scheduling
		runner.AfterCommit(ctx, func(taskCtx context.Context) {
			var c int
			_ = db.QueryRow(`SELECT count(*) FROM effects WHERE note = $1`, strconv.Itoa(n)).Scan(&c)
			_, hasTx := inbox.Tx(taskCtx)
			got <- seen{attempt: n, committed: c == 1, tx: hasTx}
		})
		if attempt == 1 {
			return errors.New("test: the first attempt fails and rolls back")
		}

		return nil
	}, inbox.RetryPolicy{Attempts: 2, Pauses: []time.Duration{time.Millisecond}})
	require.NoError(t, f(context.Background(), message("t", "id-1")))

	select {
	case s := <-got:
		assert.Equal(t, seen{attempt: 2, committed: true}, s,
			"only the committed attempt's task runs, after the commit")
	case <-time.After(2 * time.Second):
		t.Fatal("the task did not run")
	}
	select {
	case s := <-got:
		t.Fatalf("a task of the rolled-back attempt ran: %+v", s)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestAfterCommit_AnAbortedMessageRunsNoTask(t *testing.T) {
	db, in := inboxDB(t)
	runner := tasks.New(context.Background())

	ran := make(chan struct{}, 1)
	f := in.InTx("t", beginOn(db), func(ctx context.Context, _ *inbox.Message) error {
		runner.AfterCommit(ctx, func(context.Context) { ran <- struct{}{} })

		return inbox.Abort(errors.New("test: nothing of it may commit"))
	}, inbox.RetryPolicy{})
	_ = f(context.Background(), message("t", "id-1"))

	assert.Zero(t, runner.Drain(context.Background()))
	select {
	case <-ran:
		t.Fatal("the task of an aborted message ran")
	default:
	}
}

func TestAfterCommit_OutsideATxMessageRunsAtOnce(t *testing.T) {
	runner := tasks.New(context.Background())
	started := make(chan any)
	release := make(chan struct{})
	runner.AfterCommit(context.WithValue(context.Background(), traceKey{}, "trace-1"), func(ctx context.Context) {
		started <- ctx.Value(traceKey{})
		<-release
	})

	select {
	case trace := <-started:
		assert.Equal(t, "trace-1", trace)
	case <-time.After(2 * time.Second):
		t.Fatal("the task did not start while its caller went on")
	}
	close(release)
}

func TestGo_InATxMessageRunsBeforeTheCommit(t *testing.T) {
	db, in := inboxDB(t)
	runner := tasks.New(context.Background())

	// the task reads on another connection while the handler's transaction is still open
	seen := make(chan int, 1)
	duringHandler := -1
	f := in.InTx("t", beginOn(db), func(ctx context.Context, _ *inbox.Message) error {
		tx, _ := inbox.Tx(ctx)
		if _, err := tx.ExecContext(ctx, `INSERT INTO effects VALUES ('handler')`); err != nil {
			return err
		}
		runner.Go(ctx, func(context.Context) {
			var n int
			_ = db.QueryRow(`SELECT count(*) FROM effects`).Scan(&n)
			seen <- n
		})
		select {
		case duringHandler = <-seen:
		case <-time.After(500 * time.Millisecond):
		}

		return nil
	}, inbox.RetryPolicy{})
	require.NoError(t, f(context.Background(), message("t", "id-1")))

	assert.Equal(t, 0, duringHandler, "the task ran while the handler ran, before its row was committed")
	require.Zero(t, runner.Drain(context.Background()))
}

// DEV-17528, the second class: the inbox worker ends a run's context as soon as its handler returns, so a task
// on it would fail with context canceled; and nothing would end a task on context.WithoutCancel at shutdown.
func TestAfterCommit_TheTaskContextKeepsTheValuesAndEndsWithTheProcess(t *testing.T) {
	process, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := tasks.New(process, tasks.WithDetach(func(ctx context.Context) context.Context {
		return context.WithValue(ctx, joinKey{}, nil)
	}))

	type ended struct {
		alive bool
		trace any
		join  any
		err   error
	}
	done := make(chan ended, 1)
	msg, endMessage := context.WithCancel(context.WithValue(
		context.WithValue(context.Background(), traceKey{}, "trace-1"), joinKey{}, "the joined tx"))
	afterMessage, checked := make(chan struct{}), make(chan struct{})
	runner.AfterCommit(msg, func(ctx context.Context) {
		<-afterMessage
		alive := ctx.Err() == nil
		close(checked)
		<-ctx.Done()
		done <- ended{alive: alive, trace: ctx.Value(traceKey{}), join: ctx.Value(joinKey{}), err: ctx.Err()}
	})
	endMessage()
	close(afterMessage)
	<-checked

	cancel()
	select {
	case got := <-done:
		assert.True(t, got.alive, "the end of the message does not end the task")
		assert.Equal(t, "trace-1", got.trace, "the task keeps the message's values")
		assert.Nil(t, got.join, "WithDetach drops the service's join to the transaction")
		require.ErrorIs(t, got.err, context.Canceled, "the process context ends the task")
	case <-time.After(2 * time.Second):
		t.Fatal("the cancel of the process context did not end the task")
	}
}

// The worker's runs: a replayed InTx dead letter starts its tasks at its commit inside the run, a deferred
// handler while it runs. Both runs end their context when the handler returns.
func TestAfterCommit_ATaskOfAWorkerRunOutlivesTheRun(t *testing.T) {
	db, in := inboxDB(t)
	process, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := tasks.New(process)

	done := make(chan error, 2)
	task := func(taskCtx context.Context) {
		select {
		case <-taskCtx.Done():
			done <- taskCtx.Err()
		case <-time.After(300 * time.Millisecond):
			_, err := db.ExecContext(taskCtx, `INSERT INTO effects VALUES ('task')`)
			done <- err
		}
	}

	failed := false
	replayed := in.InTx("replayed", beginOn(db), func(ctx context.Context, _ *inbox.Message) error {
		if !failed {
			failed = true

			return errors.New("test: the first delivery fails, the message is a dead letter")
		}
		runner.AfterCommit(ctx, task)

		return nil
	}, inbox.RetryPolicy{})
	require.NoError(t, replayed(context.Background(), message("replayed", "id-1")))
	n, err := in.Replay(context.Background(), "replayed", "id-1")
	require.NoError(t, err)
	require.Equal(t, int64(1), n, "the dead letter is queued again")

	deferred := in.Defer("deferred", func(*inbox.Message) string { return "company" },
		func(ctx context.Context, _ *inbox.Message) error {
			runner.AfterCommit(ctx, task)

			return nil
		}, inbox.RetryPolicy{})
	require.NoError(t, deferred(context.Background(), message("deferred", "id-2")))

	w, err := in.Worker(inbox.WorkerOptions{HeartbeatDB: db, Poll: 10 * time.Millisecond})
	require.NoError(t, err)
	w.Start(context.Background())
	t.Cleanup(func() { _ = w.Stop(context.Background()) })

	for range 2 {
		select {
		case taskErr := <-done:
			require.NoError(t, taskErr, "the task's context ended with the worker's run")
		case <-time.After(5 * time.Second):
			t.Fatal("the task did not run")
		}
	}
	var effects int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM effects WHERE note = 'task'`).Scan(&effects))
	assert.Equal(t, 2, effects)
}

// DEV-17528, the third class: the drain waits for the tasks, bounds them, and no task starts after it.
func TestDrain_WaitsForTheRunningTasks(t *testing.T) {
	runner := tasks.New(context.Background())
	release := make(chan struct{})
	child := make(chan struct{})
	runner.Go(context.Background(), func(ctx context.Context) {
		<-release
		runner.Go(ctx, func(context.Context) { close(child) }) // started during the drain: taken
	})

	drained := make(chan int)
	go func() { drained <- runner.Drain(context.Background()) }()
	select {
	case <-drained:
		t.Fatal("Drain returned while a task runs")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	assert.Zero(t, <-drained)
	select {
	case <-child:
	default:
		t.Fatal("Drain returned before the task its task started")
	}
}

func TestDrain_ReturnsTheTasksLeftAtItsEnd(t *testing.T) {
	log, metrics := &recordingLog{}, &countingMetrics{}
	runner := tasks.New(context.Background(), tasks.WithLogger(log), tasks.WithMetrics(metrics))
	release := make(chan struct{})
	defer close(release)
	for range 2 {
		runner.Go(context.Background(), func(context.Context) { <-release })
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	assert.Equal(t, 2, runner.Drain(ctx))
	assert.Less(t, time.Since(start), time.Second, "Drain stops at its context's end")
	assert.Equal(t, [4]int{2, 0, 0, 2}, metrics.get(), "started, panicked, refused, abandoned")
	require.NotNil(t, log.find("warn", "still running at the end of the drain"))
}

func TestDrain_ThenNewTasksAreRefused(t *testing.T) {
	db, in := inboxDB(t)
	log, metrics := &recordingLog{}, &countingMetrics{}
	runner := tasks.New(context.Background(), tasks.WithLogger(log), tasks.WithMetrics(metrics))
	require.Zero(t, runner.Drain(context.Background()))

	ran := make(chan string, 3)
	runner.Go(context.Background(), func(context.Context) { ran <- "go" })
	runner.AfterCommit(context.Background(), func(context.Context) { ran <- "after commit, no message" })
	// a message that commits after the drain, as one still running when the consumers' budget ended
	f := in.InTx("t", beginOn(db), func(ctx context.Context, _ *inbox.Message) error {
		runner.AfterCommit(ctx, func(context.Context) { ran <- "after commit" })

		return nil
	}, inbox.RetryPolicy{})
	require.NoError(t, f(context.Background(), message("t", "id-1")))

	select {
	case name := <-ran:
		t.Fatalf("a task after the drain ran: %s", name)
	case <-time.After(100 * time.Millisecond):
	}
	assert.Equal(t, [4]int{0, 0, 3, 0}, metrics.get(), "started, panicked, refused, abandoned")
	require.NotNil(t, log.find("error", "not started: the runner is drained"))
}

// blockingMetrics holds the first Started until released, as a task scheduled just when the drain begins.
type blockingMetrics struct {
	countingMetrics
	once      sync.Once
	inStarted chan struct{}
	release   chan struct{}
}

func (m *blockingMetrics) Started() {
	m.once.Do(func() {
		close(m.inStarted)
		<-m.release
	})
	m.countingMetrics.Started()
}

// A task that passed the drained check when Drain began is counted by Drain: none starts unseen after it.
func TestDrain_WaitsForATaskBeingStarted(t *testing.T) {
	metrics := &blockingMetrics{inStarted: make(chan struct{}), release: make(chan struct{})}
	runner := tasks.New(context.Background(), tasks.WithLogger(&recordingLog{}), tasks.WithMetrics(metrics))

	taskDone := make(chan struct{})
	go runner.Go(context.Background(), func(context.Context) { <-taskDone })
	<-metrics.inStarted

	drained := make(chan int, 1)
	go func() { drained <- runner.Drain(context.Background()) }()
	select {
	case left := <-drained:
		t.Fatalf("Drain returned %d while a task was being started", left)
	case <-time.After(100 * time.Millisecond):
	}

	close(metrics.release)
	select {
	case left := <-drained:
		assert.Equal(t, 1, left, "the task started under the drain is counted as left")
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return")
	}
	close(taskDone)
}

func TestGo_RecoversAndLogsAPanic(t *testing.T) {
	log, metrics := &recordingLog{}, &countingMetrics{}
	runner := tasks.New(context.Background(), tasks.WithLogger(log), tasks.WithMetrics(metrics))
	runner.Go(context.Background(), func(context.Context) { panic("boom") })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.Zero(t, runner.Drain(ctx))
	line := log.find("error", "panicked")
	require.NotNil(t, line)
	assert.Equal(t, []any{"panic", "boom"}, line.args[:2])
	assert.Equal(t, [4]int{1, 1, 0, 0}, metrics.get(), "started, panicked, refused, abandoned")
}

func TestDrainStep_FailsWhileATaskRuns(t *testing.T) {
	log := &recordingLog{}
	runner := tasks.New(context.Background(), tasks.WithLogger(log))
	release := make(chan struct{})
	defer close(release)
	runner.Go(context.Background(), func(context.Context) { <-release })

	step := runner.DrainStep("post-commit tasks", 50*time.Millisecond)
	start := time.Now()
	shutdown.Run(log, step)
	assert.Less(t, time.Since(start), time.Second, "the step ends at its budget")
	line := log.find("error", "shutdown: post-commit tasks")
	require.NotNil(t, line)
	assert.Equal(t, []any{"error", errors.New("1 tasks still running")}, line.args[:2])
}
