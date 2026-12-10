# delivery

Reliable Kafka delivery for a service on PostgreSQL: a transactional **outbox** for what it sends, an
**inbox** for what it consumes, a **runner** for the work after a message's commit, and the **shutdown**
that stops them in order.

| package | what it does |
|---|---|
| `outbox` | writes Kafka records into a table in the caller's transaction; a relay in every pod sends them and deletes each one once Kafka acknowledged it |
| `outbox/ce` | a cloudevents publisher on top of the outbox (`Push`, `PushTx`), records encoded as the cloudevents `kafka_sarama` sender encodes them |
| `inbox` | records every consumed message in a table: duplicates are skipped, failures are retried in process and kept as dead letters, an offset is marked only once its row is written; same-transaction handlers, deferred (long) handlers |
| `tasks` | runs the work a handler starts after its message committed (never after a rollback), on a context the shutdown ends, with a drain |
| `shutdown` | stops the service in steps, each with a budget of its own |
| `outbox/outboxprom`, `inbox/inboxprom`, `tasks/tasksprom` | Prometheus metrics |
| `cmd/migrations` | writes the go-migrate files of the tables into the service's migration directory |

It is its own Go module, apart from the root `github.com/billz-2/packages`, so that a service can take it
without upgrading the root module (logger, tracing). The packages import only the standard library, sarama,
cloudevents (`outbox/ce` only) and the Prometheus client (the `*prom` packages); `imports_test.go` keeps it so.

The first service on it is `billz_inventory_service_v2`; its `docs/outbox.md` and `docs/inbox.md` are the
runbook of a service in production.

## Quick start: 7 steps

Follow the steps in order. The code of steps 3–6 is copied from `example_test.go`, the whole wiring of an
order_service-style service in one function, which `go vet` and `go test` compile. `readme_test.go` fails
when a Go snippet here is not in an `example_test.go` of the module, and compiles the snippets of steps 3–6,
in their order, as one program (the logger adapter below, which imports the root module, is compiled
apart). `// …` marks code left out.

### 1. `go get`

```
go get github.com/billz-2/packages/delivery@v0.2.0
```

The packages take `database/sql` types (`*sql.DB`, or `*sqlx.DB`, which has the same methods) and read
PostgreSQL errors through `SQLState()`: `lib/pq` and the `pgx` stdlib driver both work. PostgreSQL 12 or
later.

### 2. Generate the migrations

From the service's repository root, with the same version as in `go.mod`:

```
go run github.com/billz-2/packages/delivery/cmd/migrations@v0.2.0 -dir migrations/postgres
```

In a directory whose last migration is `000041_…`, it prints:

```
wrote migrations/postgres/000042_outbox.up.sql
wrote migrations/postgres/000042_outbox.down.sql
wrote migrations/postgres/000043_processed_events.up.sql
wrote migrations/postgres/000043_processed_events.down.sql
Pass the same table names to outbox.New(db, outbox.Options{Table: "outbox", FailedTable: "outbox_failed", …}) and inbox.New(db, inbox.Options{Table: "processed_events", …}); the default names need no option. Commit the files; CD applies them before the pods start.
```

- The numbers follow the highest one in the directory, as wide as it (`migrate create -seq -digits 6`
  gives 6); an empty directory starts at `000001`.
- Each file starts with a header: the command, the module version it ran from, and "do not edit".
- `-outbox-table`, `-failed-table`, `-inbox-table` name the tables (pass the same names to `outbox.New` and
  `inbox.New`); `-only outbox` or `-only inbox` writes one side; `-dry-run` prints the files and writes
  nothing.
- It never overwrites a file. It refuses, with exit code 1, a directory that does not exist and a directory
  whose `*.up.sql` already creates one of the tables (`CREATE TABLE`, quoted or not, qualified or not,
  `IF NOT EXISTS` or not; commented-out DDL does not count). After an upgrade, see [Upgrading](#upgrading).
- It reads `CREATE TABLE` only: a table dropped since, or created by `ALTER TABLE … RENAME TO`, is not seen as
  gone or there. If the tables are really absent, `-skip-table-check` writes the files anyway (still never
  over an existing file).
- In a repository that vendors its modules (`GOFLAGS=-mod=vendor`, or a `vendor/` directory), `go run …@v`
  fails with "cannot query module due to -mod=vendor": run it as
  `GOFLAGS=-mod=mod go run github.com/billz-2/packages/delivery/cmd/migrations@v0.2.0 -dir migrations/postgres`.

### 3. The outbox, the publisher and the relay

Steps 3–6 are, in this order, the body of `func run(cfg Config, log Logger) error`; `main` calls it with the
service's config and logger. The imports and the helpers it uses come first (`readme_test.go` compiles them
with the steps as one program):

<!-- readme_test: imports -->
```go
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	// …
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/IBM/sarama"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/billz-2/packages/delivery/inbox"
	"github.com/billz-2/packages/delivery/inbox/inboxprom"
	"github.com/billz-2/packages/delivery/outbox"
	"github.com/billz-2/packages/delivery/outbox/ce"
	"github.com/billz-2/packages/delivery/outbox/outboxprom"
	"github.com/billz-2/packages/delivery/shutdown"
	"github.com/billz-2/packages/delivery/tasks"
	"github.com/billz-2/packages/delivery/tasks/tasksprom"
)
```

<!-- readme_test: file -->
```go
// Logger is what the steps pass as log: *slog.Logger, or the adapter of the README's Logger section.
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

type Config struct {
	DSN          string // a URL (postgres://…) or key=value pairs
	MaxOpenConns int
	Brokers      []string
	GroupID      string
	HTTPAddr     string
}

const service = "billz_order_service"
// …
// openPool opens a pool of size connections whose sessions are named in pg_stat_activity.
func openPool(dsn, name string, size int) (*sql.DB, error) {
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		q := u.Query()
		q.Set("application_name", name)
		u.RawQuery = q.Encode()
		dsn = u.String()
	} else {
		dsn += " application_name=" + name
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(size)
	db.SetMaxIdleConns(size)

	return db, nil
}

// check fails when a table is missing: a pod should exit then rather than fail its first transaction.
func check(ctx context.Context, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	return f(ctx)
}
```

The first part of `run`: the process context, the signals, the pools, the outbox, the publisher and the
relay.

<!-- readme_test: run -->
```go
// The process context: the shutdown cancels it after the drain of the tasks, not at SIGTERM.
process, cancel := context.WithCancel(context.Background())
defer cancel()
// Subscribed first: a SIGTERM during the start still gets the ordered shutdown.
stop, unsubscribe := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
defer unsubscribe()

db, err := openPool(cfg.DSN, "order-service", cfg.MaxOpenConns) // the main pool
if err != nil {
	return err
}
relayDB, err := openPool(cfg.DSN, "order-outbox-relay", 2) // pools of their own
if err != nil {
	return err
}
heartbeatDB, err := openPool(cfg.DSN, "order-inbox-heartbeat", 2)
if err != nil {
	return err
}

// The outbox, the publisher and the relay
obMetrics, err := outboxprom.New(prometheus.DefaultRegisterer, service)
if err != nil {
	return err
}
ob, err := outbox.New(db, outbox.Options{Service: service, Logger: log, Metrics: obMetrics})
if err != nil {
	return err
}
if err = check(process, ob.Check); err != nil {
	return err // the migrations are not applied
}

kafkaConfig := sarama.NewConfig()
outbox.ProducerConfig(kafkaConfig) // acks=all, idempotent, one request in flight
client, err := sarama.NewClient(cfg.Brokers, kafkaConfig)
if err != nil {
	return err
}
producer, err := outbox.NewProducer(client)
if err != nil {
	return err
}
pub := ce.NewPublisher(ob, ce.Options{PartitionKeyExtension: "partitionkey",
	MaxMessageBytes: kafkaConfig.Producer.MaxMessageBytes})
pub.AddTopic("v2.order_service.sale.deleted") // Push refuses a topic that was not added
pub.AddTopic("v2.order_service.sale.delete.failed")

relay, err := ob.Relay(relayDB, producer, outbox.RelayOptions{})
if err != nil {
	return err
}
relay.Start()
admin, err := sarama.NewClusterAdmin(cfg.Brokers, sarama.NewConfig())
if err != nil {
	return err
}
go ob.ReportDurability(process, admin, pub.Topics(), 4) // logs and counts the weak topics; never fails
```

- `Options.Service` is required: the relay's lock key and session name derive from it. Keep `LockKey` and
  `ApplicationName` fixed once in production: every pod of a table must share the lock, the pods of the
  previous version during a deploy too.
- `Check` fails when a table is missing; the pod should exit then, not fail its first business transaction.
- The relay's pool of 2 connections keeps a busy main pool from stalling it. `outbox.Router` sends each
  topic through the producer of its choice (for example a separate client for heavy topics).
- A statement cache on the relay's connections (pgx, prepared statements through pgbouncer) is fine: each
  round forces a custom plan for its read.
- `PushTx(ctx, tx, topic, event, key)` writes a record in the business transaction; `Push` writes at once on
  the outbox's pool. `ce.IsLasting(err)` is a refusal that writing again will not fix (a topic that was not
  added, an event that does not encode, a record over `MaxMessageBytes`).
- Set the brokers' `Version` on the sarama configs (the producer's, the consumer group's, the admin's) as
  the service does today; the example keeps sarama's defaults.

### 4. The inbox and the consumers

The handlers start post-commit tasks, so the runner of step 5 comes first. Then the inbox, the consumer
and the worker:

<!-- readme_test: run -->
```go
// The post-commit tasks, before the handlers that start them
taskMetrics, err := tasksprom.New(prometheus.DefaultRegisterer, service)
if err != nil {
	return err
}
runner := tasks.New(process, tasks.WithLogger(log), tasks.WithMetrics(taskMetrics))

// The inbox and the consumers
inMetrics, err := inboxprom.New(prometheus.DefaultRegisterer, service)
if err != nil {
	return err
}
in, err := inbox.New(db, inbox.Options{Service: service, DeadRetention: 14 * 24 * time.Hour,
	Logger: log, Metrics: inMetrics})
if err != nil {
	return err
}
if err = check(process, in.Check); err != nil {
	return err
}
in.LimitTx(cfg.MaxOpenConns / 2) // InTx transactions open at once; the rest of the pool serves the others

sales := &saleHandlers{pub: pub, runner: runner}
begin := func(ctx context.Context) (*sql.Tx, func(), error) {
	tx, beginErr := db.BeginTx(ctx, nil)

	return tx, nil, beginErr
}
group, err := sarama.NewConsumerGroup(cfg.Brokers, cfg.GroupID, sarama.NewConfig())
if err != nil {
	return err
}
consumer := inbox.NewConsumer(group, inbox.ConsumerOptions{Logger: log})
consumer.Handle("v2.order_service.sale.delete",
	in.InTx("v2.order_service.sale.delete", begin, sales.delete, inbox.DefaultRetry))

worker, err := in.Worker(inbox.WorkerOptions{HeartbeatDB: heartbeatDB})
if err != nil {
	return err
}
worker.Start(process) // runs deferred and replayed messages, and the retention
select {
case <-consumer.Run(process): // closed once the first session is set up
case <-stop.Done(): // a SIGTERM before it: the shutdown below runs all the same
}
```

The handler runs in the message's transaction (`InTx`). It and its helpers are declared next to `run`:

<!-- readme_test: file -->
```go
type saleDelete struct {
	SaleID    string   `json:"sale_id"`
	CompanyID string   `json:"company_id"`
	ItemIDs   []string `json:"item_ids"`
}

type saleHandlers struct {
	pub    *ce.Publisher
	runner *tasks.Runner
}

// delete runs in the message's transaction: the claim of the inbox row, the delete, its event and its
// answer commit together or not at all.
func (h *saleHandlers) delete(ctx context.Context, m *inbox.Message) error {
	tx, _ := inbox.Tx(ctx)
	var req saleDelete
	if err := json.Unmarshal(m.Value, &req); err != nil {
		inbox.OnRow(ctx, h.answer(m, "v2.order_service.sale.delete.failed", err))

		return nil // done, with its failure answer
	}

	_, err := tx.ExecContext(ctx, `DELETE FROM sales WHERE id = $1 AND company_id = $2`,
		req.SaleID, req.CompanyID)
	if inbox.Transient(err) {
		return err // rolled back, runs again by its retry policy
	} else if err != nil {
		inbox.OnRow(ctx, h.answer(m, "v2.order_service.sale.delete.failed", err))

		return inbox.Abort(err) // nothing of it commits but the failure answer
	}
	deleted := event("sale.deleted", req) // built now, from what the handler holds
	if err = h.pub.PushTx(ctx, tx, "v2.order_service.sale.deleted", deleted, req.CompanyID); err != nil {
		return err
	}

	saleID, items := req.SaleID, slices.Clone(req.ItemIDs) // take the data now: the task runs after the commit
	h.runner.AfterCommit(ctx, func(ctx context.Context) {
		refreshSearch(ctx, saleID, items) // after the commit, never after a rollback
	})

	return nil
}

// answer is the failure answer, written with the inbox row so that it commits with it.
func (h *saleHandlers) answer(m *inbox.Message, topic string, cause error) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		return h.pub.PushTx(ctx, tx, topic, event("sale.delete.failed", map[string]string{
			"request_id": m.ID, "error": cause.Error(),
		}), "")
	}
}

func event(kind string, data any) cloudevents.Event {
	e := cloudevents.NewEvent()
	e.SetID(uuid.NewString()) // a new id for every event, every portion of a split one too
	e.SetSource(service)
	e.SetType(kind)
	_ = e.SetData(cloudevents.ApplicationJSON, data)

	return e
}

func refreshSearch(context.Context, string, []string) {}
```

`refreshSearch` stands for the service's own post-commit work. The consumer name is the first argument of
`After`, `InTx` and `Defer`; inventory uses the topic. Set the consumer group's `Version` and
`Consumer.Offsets.Initial` as the service needs. See [The inbox](#the-inbox) for the handler modes,
failures, retries and dead letters.

### 5. Post-commit tasks with `tasks.Runner`

Step 4 created the runner (`tasks.New(process, …)`) and the handler starts its task after its writes:

```go
saleID, items := req.SaleID, slices.Clone(req.ItemIDs) // take the data now: the task runs after the commit
h.runner.AfterCommit(ctx, func(ctx context.Context) {
	refreshSearch(ctx, saleID, items) // after the commit, never after a rollback
})
```

- `AfterCommit(ctx, fn)` inside an `InTx` message starts fn on its own goroutine once the message committed,
  and never if it rolls back (a failed attempt, `Abort`, a refused commit). Outside one it starts fn now.
  `Go(ctx, fn)` starts fn now, also inside a message, before its commit.
- fn gets `inbox.TaskContext(process, ctx)`: the message's values (trace, company, logger fields) without its
  transaction, row writes and cause slot, and the end of `process`. The worker cancels a message's context as
  soon as its handler returns; `process` ends at the shutdown.
- A panic in fn is recovered and logged with its stack. After `Drain` the runner refuses new tasks and logs
  each one.
- If the service joins its repositories to the message's transaction through the context (as inventory's
  `database.Joiner`), pass `tasks.WithDetach(f)` with the f that drops that join: the transaction is over
  when the task runs.

**Take the data before scheduling.** The task runs after the handler returned; a closure reads its variables
when it runs, not when it is built. This is the bug of DEV-17528:

```go
runner.AfterCommit(ctx, func(ctx context.Context) {
	syncItems(ctx, req.ID, req.Items) // WRONG: reads req.Items after the commit; the handler set it to nil
})

req.Items = nil
```

No linter checks it; in review, read each task as `go vet` would report it:

```
sale.go:42:3: the task reads req.Items after AfterCommit, and the handler sets req.Items after it: take a copy before
```

The fix (`tasks/example_test.go`, which runs):

```go
id, items := req.ID, slices.Clone(req.Items) // taken now
runner.AfterCommit(ctx, func(ctx context.Context) { syncItems(ctx, id, items) })

req.Items = nil // the answer carries no items
```

### 6. The shutdown

The end of `run`: the service's HTTP server, the wait for SIGTERM, and the steps in their order.

<!-- readme_test: run -->
```go
// The service's HTTP server, then the shutdown in this order
server := &http.Server{Addr: cfg.HTTPAddr, ReadHeaderTimeout: 10 * time.Second}
go func() {
	if serveErr := server.ListenAndServe(); !errors.Is(serveErr, http.ErrServerClosed) {
		log.Error("the HTTP server stopped", "error", serveErr)
	}
}()
<-stop.Done()

steps := []shutdown.Step{
	shutdown.Delay("http drain delay", 5*time.Second), // the load balancer takes the pod out
	{Name: "http server", Budget: 10 * time.Second, Run: server.Shutdown},
	{Name: "consumers and inbox worker", Budget: 20 * time.Second,
		Run: shutdown.Together(consumer.Stop, worker.Stop)},
	runner.DrainStep("post-commit tasks", 8*time.Second),
	shutdown.Func("cancel the process context", cancel), // ends the tasks the drain left
	{Name: "outbox relay and kafka clients", Budget: 6 * time.Second, Run: func(context.Context) error {
		return errors.Join(relay.Close(), producer.Close(), client.Close(), admin.Close())
	}},
	{Name: "database pools", Budget: 2 * time.Second, Run: func(context.Context) error {
		return errors.Join(db.Close(), relayDB.Close(), heartbeatDB.Close())
	}},
}
log.Info("shutting down", "worst_case", shutdown.Worst(steps...).String()) // < the grace period
shutdown.Run(log, steps...)

return nil
```

| # | step | budget (inventory's) | why here |
|---|---|---|---|
| 0 | HTTP drain delay | 5 s | the load balancer and kube-proxy take a terminating pod out a few seconds after SIGTERM |
| 1 | HTTP server | 10 s | no new request starts a task or writes to the outbox |
| 2 | consumers and the inbox worker, together | 20 s | no new message; the running ones finish, are recorded and marked; the session commits, the pod leaves the group |
| 3 | drain the post-commit tasks | 8 s | `process` is still alive: what the tasks write reaches the outbox |
| 4 | cancel `process` | | ends the tasks the drain left, before the clients and the pools close under them |
| 5 | relay, producer, Kafka clients | 6 s | the relay sends what the steps before wrote; `Relay.Close` waits up to `CloseTimeout` (5 s) |
| 6 | database pools | 2 s | last: everything before them uses them |

- `shutdown.Run` gives each step a context that ends at its budget and goes on past a step still running
  200 ms (`Overrun`) after it. `shutdown.Worst(steps...)` is the longest it can take, 52.2 s for the steps
  above: keep it below `terminationGracePeriodSeconds` (inventory's is 60 s); a test of the service can pin
  it. A `Delay` of 0 (a drain delay off in config) is a step that does nothing.
- Do not derive `process` from `signal.NotifyContext`: SIGTERM would cancel the tasks before the drain.
- A message still running at the end of step 2 is cut by step 4 and runs again after the restart.
- `ExampleRun` in `shutdown/example_test.go` runs this order with stand-ins.

### 7. Metrics and alerts

`outboxprom.New(reg, namespace)`, `inboxprom.New(reg, namespace)` and `tasksprom.New(reg, namespace)`
register the series with the service's namespace (inventory: `billz_inventory_service_v2`); pass them as
`Options.Metrics` and `tasks.WithMetrics`.

| metric | |
|---|---|
| `<ns>_outbox_sent_total{topic}` | records Kafka acknowledged |
| `<ns>_outbox_send_failures_total{topic}` | failed sends; each is tried again, or set aside |
| `<ns>_outbox_set_aside_total{topic}` | records moved to `outbox_failed` |
| `<ns>_outbox_oldest_row_age_seconds` | age of the oldest row, 0 when empty, read by every relay every 15 s |
| `<ns>_outbox_kafka_weak_topics` | published topics on which `acks=all` can still lose a record, or that could not be described; -1 when the check did not run |
| `<ns>_inbox_messages_total{consumer,result}` | `done`, `duplicate`, `retry`, `dead`, `skipped`, `queued` |
| `<ns>_inbox_tx_duration_seconds{consumer,group}` | an `InTx` attempt's transaction |
| `<ns>_inbox_tx_slot_wait_seconds{consumer,group}` | the wait for an `InTx` slot of its group (`LimitTx`, `LimitTxGroup`) |
| `<ns>_inbox_dead_rows` | dead rows kept, read every 60 s |
| `<ns>_inbox_queued_oldest_age_seconds{consumer}` | the oldest queued message of a deferred consumer |
| `<ns>_background_tasks_started_total` | post-commit tasks started |
| `<ns>_background_tasks_abandoned_total{reason}` | tasks that did not finish: `panic`, `drain_timeout`, `refused` (after the drain) |

```
max(<ns>_outbox_oldest_row_age_seconds) > 60     for 2m   warning
max(<ns>_outbox_oldest_row_age_seconds) > 300    for 1m   page
absent(<ns>_outbox_oldest_row_age_seconds)       for 5m   page      # no relay runs
sum by (topic) (increase(<ns>_outbox_set_aside_total[10m])) > 0     page
sum by (topic) (increase(<ns>_outbox_send_failures_total[5m])) > 0  warning
<ns>_outbox_kafka_weak_topics != 0               for 10m  warning   # staging and prod
increase(<ns>_inbox_messages_total{result="dead"}[15m]) > 0         warning
increase(<ns>_inbox_messages_total{result="skipped"}[15m]) > 0      page
<ns>_inbox_queued_oldest_age_seconds > 900                          warning
increase(<ns>_background_tasks_abandoned_total{reason="panic"}[15m]) > 0   warning
```

## Logger

Every package takes a slog-shaped `Logger`: `Info`, `Warn`, `Error` with key-value pairs (`shutdown` needs
`Info` and `Error` only). **`*slog.Logger` satisfies them as it is**; `example_test.go` asserts it. Without
one, the outbox, the inbox, the consumer and the runner log to `slog.Default()`.

For `github.com/billz-2/packages/pkg/logger`, copy this adapter into the service (for example
`pkg/logadapter/logadapter.go`). The module does not ship it: it would make the module require the root
module. It is inventory's `pkg/logadapter`, compiled against the root module v0.4.3 and master's logger.

```go
// Package logadapter lets the delivery packages log through the service's logger: they take a slog-shaped
// Logger, with key-value pairs for fields.
package logadapter

import "github.com/billz-2/packages/pkg/logger"

type Logger struct{ log logger.Logger }

func New(log logger.Logger) Logger { return Logger{log: log} }

func (l Logger) Info(msg string, args ...any)  { l.log.Info(msg, fields(args)...) }
func (l Logger) Warn(msg string, args ...any)  { l.log.Warn(msg, fields(args)...) }
func (l Logger) Error(msg string, args ...any) { l.log.Error(msg, fields(args)...) }

// fields reads args as slog does: a key and its value, and "!BADKEY" for a value without a string key.
func fields(args []any) []logger.Field {
	var out []logger.Field
	for len(args) > 0 {
		key, ok := args[0].(string)
		if !ok || len(args) == 1 {
			out = append(out, logger.Any("!BADKEY", args[0]))
			args = args[1:]

			continue
		}
		if err, isErr := args[1].(error); isErr && key == "error" {
			out = append(out, logger.Error(err))
		} else {
			out = append(out, logger.Any(key, args[1]))
		}
		args = args[2:]
	}

	return out
}
```

Then `main` calls `run(cfg, logadapter.New(logger.New(cfg.LogLevel, cfg.ServiceName)))`: the adapter is a
`Logger` of step 3, like `*slog.Logger`.

## Guarantees and limits

**Outbox**

- A record written with `PushTx` / `Publish(ctx, tx, …)` is sent if and only if `tx` commits. `Push` (no
  transaction) writes at once on the outbox's pool; a nil error means "stored, will be sent", also while
  Kafka is down.
- At least once. A round that does not commit sends its acknowledged rows again; consumers deduplicate on
  the `ce_id` header (the inbox does).
- Per topic and key, records reach Kafka in the order of their rows (id order among the committed rows: a
  later insert that commits first can go first): one at a time, the next only after Kafka acknowledged the
  one before; a failing record holds back the rest of its topic, with a back-off of
  1 s doubling to 30 s. Other topics go on.
- A record that can never be sent (too large, an invalid topic, `INVALID_RECORD`, a topic unknown for
  2 minutes) moves to `outbox_failed`, and the rest of its key goes on without it: its key's order is broken
  at that record.
- One round at a time across all pods (an advisory lock). A pod lost in a round holds the outbox for at most
  `IdleTimeout` (60 s).
- Order can still break when the round's PostgreSQL session ends while its send is still at Kafka and the
  pod lives on (a partition from PostgreSQL over 60 s, a failover): another pod sends the same rows while
  sarama may still deliver them.
- `acks=all` is only as strong as the topic: see [Kafka durability](#kafka-durability).

**Inbox**

- Key of a row: `(consumer, event_id, digest)` = the consumer name, the `ce_id` header (or
  `topic/partition/offset` without one) and the first 16 bytes of the value's sha256. A redelivery is
  skipped while its done row is kept (`Retention`, 72 h by default). Two messages with the same `ce_id`
  and value but other headers count as one.
- `After`: the handler runs with its own writes, then the done row (and its row writes, `OnRow`) are
  written in one transaction. A crash between the two, or a second delivery while it runs, runs the handler
  twice.
- `InTx`: the claim of the row, the handler's writes, its outbox records and its answer are one
  transaction: all or nothing. A second delivery waits for the first one's commit and is skipped.
- A partition runs one message at a time; a failing message runs again in process, never through a
  rebalance.
- `Defer`: one message of a key at a time across the pods, under a lease of 2 minutes kept by heartbeats; a
  lost pod's message runs again after the lease, so a deferred handler must be safe to cut and run again.
- Dead letters stay in the table (status 2) with their payload, headers, error and attempts until
  `DeadRetention`, or for ever when it is 0.

**Post-commit tasks**

- A task of an `InTx` message starts only after its commit, and not at all after a rollback. It runs at
  most once: a task lost with its pod, cut at the shutdown, or refused after the drain is not run again.
  Whatever must not be lost goes through `PushTx` in the message's transaction (an event a consumer acts
  on), not in a task.
- The drain waits for the running tasks, those they start included, up to its budget; the cancel of
  `process` ends the rest.
- No limit on the tasks running at once: a handler that starts many should batch them in one task.

## The inbox

- **`InTx`.** `begin` (`inbox.TxStart`) begins the transaction on the service's database; the handler gets
  it as `inbox.Tx(ctx)`. The inbox swaps no pool: a statement on any other connection runs, and commits,
  outside the message. The service decides how its repositories reach that transaction (inventory joins its
  pool to it). Write the handler's events with `PushTx(ctx, tx, …)` in it, and its answer with
  `inbox.OnRow`. Each open transaction holds a connection for the whole handler, HTTP calls included.
- **Slots and groups.** `LimitTx(n)` caps the `InTx` transactions open at once; an attempt waits for a slot
  before it begins. `InGroup(g)` with `LimitTxGroup(g, n)` gives a consumer slots of its own, so that short,
  frequent messages do not wait behind long ones; the groups' limits add up to the connections they can hold.
  `BeforeTx(fn)` runs fn before each attempt takes its slot and begins: put a read over HTTP there, never in
  the transaction. It runs again on each attempt, and for a delivery the claim then finds done.
- **How a handler fails.** It returns the error of a transient cause (`inbox.Transient`: a lost connection, a
  timeout, a deadlock or serialization failure, too many connections, a server shutting down): the attempt
  is rolled back and runs again by its `RetryPolicy`. Or it returns nil with its failure answer (`OnRow`):
  the message is done. Or it returns `inbox.Abort(err)` when none of its work may commit: its work is
  rolled back and the message is done with its failure writes (`OnFailedRow`, else `OnRow`). A handler whose
  signature cannot return the error leaves it with `inbox.SetCause`, and its caller reads it with the func
  of `inbox.WithCause` and returns it. `inbox.Permanent(err)` makes a dead letter at once.
- **Retry.** `inbox.DefaultRetry` is 4 attempts with 1, 5 and 15 s between them: about 21 s, inside sarama's
  60 s rebalance timeout. Retry only a handler whose second run repeats nothing: an `InTx` handler (its
  failed attempt committed nothing) or one idempotent write. A retried handler must not call a service that
  writes.
- **Dead letters.** After the last attempt, a message whose cause is still transient, or whose handler
  panicked, is a dead row (status 2) with the failure writes of its last attempt. Every other failure is a
  done row with its failure answer. A dead message delivered again is skipped.
- **`Replay`.** `in.Replay(ctx, consumer, eventID)` queues a dead letter again; the worker of a pod that
  registered that consumer runs it with its handler and retry policy. Replay only an idempotent handler, or
  an `InTx` one (a dead letter of it committed nothing).
- **`Defer`.** For a handler that runs longer than a partition may wait: the message is queued (status 1)
  and its offset marked at once; a `Worker` runs it later, one message of a key at a time across the pods.
  Its run can be cut at any moment (the lease, the shutdown) and then runs again on another pod, so it stops
  when its context ends, or writes its results only through `OnRow` or a transaction bound to that context.
  The heartbeats need a pool of their own (`WorkerOptions.HeartbeatDB`, 2 connections).
- The consumer name is part of the row key: two deployments that share a database and consume one topic
  under one name deduplicate each other. Give them other names, or other tables.

## Common mistakes

From inventory's DEV-17528 and its runbooks.

| mistake | why it breaks | what to do |
|---|---|---|
| Data captured after scheduling | The task runs after the handler returned and reads the variable then: inventory's new stocktakings reached Elastic with no items because the handler set `request.Items = nil` for its answer. | Copy what the task needs into variables of its own before `AfterCommit` (step 5). |
| A failure answer sent from a task | A task never runs after a rollback and is lost with its pod, so the requester waits for an answer that never comes. | Write failure answers with `inbox.OnRow` / `OnFailedRow`: they commit with the row, also when the work rolls back. |
| An HTTP write in a retried handler | A retry runs the whole handler again; the rollback undoes the database, not the other service's write, which happens twice. | Retry only handlers whose calls read; a handler that calls a writing service loses its retry policy, or sends an event through `PushTx` instead. |
| A sleep inside a transaction | It holds a connection, its row locks and an `InTx` slot, and the tasks it waits for start only after the commit anyway. | Wait in a task: `AfterCommit` and a timer on the task's context. |
| A big record pushed in the transaction | Over `MaxMessageBytes`, `PushTx` refuses it (`ce.IsLasting`) and the handler fails: inventory's 1.8 MB `measurement_value.updated` of a big acceptance. | Split it into portions below the limit (inventory: 800 KiB), each a record of its own. |
| The same `ce_id` for portions | Consumers deduplicate on `ce_id`: one that keys on it alone drops every portion after the first. | A new id for every event and every portion (`uuid.NewString()`); a response may reuse its request's id. |
| An edited applied migration | migrate applies a version once: an edited file never runs where it was applied, and new databases differ from production. | Add a new migration with the difference ([Upgrading](#upgrading)). |

## Upgrading

- A version whose release notes change a template (a column, an index) needs a **new** migration in every
  service; the applied files stay as they are. The command refuses the directory, because the tables exist.
- Render the new DDL into a scratch directory and compare it with the applied file:

  ```
  go run github.com/billz-2/packages/delivery/cmd/migrations@v0.3.0 -dir "$(mktemp -d)" -dry-run
  ```

- Write the difference by hand as the next migration (`migrate create -ext sql -dir migrations/postgres -seq
  -digits 6 outbox_v0_3`): `ALTER TABLE … ADD COLUMN IF NOT EXISTS`, `CREATE INDEX CONCURRENTLY IF NOT
  EXISTS` (in a file of its own: it cannot run in a transaction), and a down migration that undoes it.
- A service with renamed tables passes the same `-outbox-table`, `-failed-table`, `-inbox-table`.
- A service that wrote its files by hand before the command (inventory's 000190 and 000191) keeps them.

## Kafka durability

The outbox deletes a row once Kafka acknowledged it, so the topic must keep what it acknowledged:

- **acks=all** and **idempotence**: `outbox.ProducerConfig`. The idempotent producer asks for a producer id at
  start (`InitProducerId`); on brokers older than 2.8 that needs the **`IdempotentWrite` cluster ACL** for the
  service principal, or the relay does not start.
- **3 replicas, `min.insync.replicas` 2, `unclean.leader.election.enable=false`** on every published topic.
  With fewer, the in-sync set can shrink to the leader, and a lost leader takes records the outbox already
  deleted: the guarantee is then that of `acks=1`.
- `ReportDurability` checks the published topics after the start (read-only; the admin client needs the
  `DescribeConfigs` ACL) and sets `outbox_kafka_weak_topics`. It logs at most two Warn lines: the weak topics
  grouped under their settings (`topics_by_settings`) and the topics it could not check grouped under their
  error (`topics_by_error`). A weak topic is the cluster's standing setting, not an event: the alert on the
  metric is what pages. It never stops the pod. `CheckDurability` is the same check for a script.
- The service principal needs write ACLs on every topic it publishes: a missing one holds that topic (the
  others go on) until it is fixed.
- With 2 of 3 replicas down the brokers refuse writes (`NOT_ENOUGH_REPLICAS`): the rows wait and go out in
  order once the replicas are back; nothing is lost or set aside.

## Versioning

- A nested module: tags are `delivery/vX.Y.Z` on the `billz-2/packages` repository (`git tag -a
  delivery/v0.2.0 -m "…"`), separate from the root's `vX.Y.Z`. A service requires
  `github.com/billz-2/packages/delivery vX.Y.Z`; the root module does not include this directory. Run
  `cmd/migrations` at the version of the service's `go.mod`.
- Its dependencies are kept at the lowest versions that work, those of the root module and of inventory, so
  that taking it upgrades nothing in a service that already uses the root module. Raise one only when the
  code needs it, and say so in the release.
- v0: the API may still change between minor versions; a change of an exported name, a default, a table's
  DDL or a metric's name is listed in the tag message. A template change also needs a new migration in
  every service (see [Upgrading](#upgrading)).
- The relay's lock key and session name, and the inbox's row key, are part of the contract between versions:
  pods of two versions run side by side during a deploy.
- v0.2.0 adds `tasks`, `tasks/tasksprom`, `shutdown` and `cmd/migrations`; v0.1.0 code builds unchanged.
