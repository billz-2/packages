package delivery_test //nolint:testableexamples // Example needs PostgreSQL and Kafka: it is compiled, not run

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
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

// *slog.Logger is the Logger of every package as it is.
var (
	_ outbox.Logger   = (*slog.Logger)(nil)
	_ inbox.Logger    = (*slog.Logger)(nil)
	_ tasks.Logger    = (*slog.Logger)(nil)
	_ shutdown.Logger = (*slog.Logger)(nil)
)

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

// The wiring of a service on the outbox, the inbox and the post-commit tasks, as the README's quick start
// gives it step by step. It needs PostgreSQL and Kafka: go vet and go test compile it, nothing runs it.
func Example() {
	cfg := Config{DSN: os.Getenv("POSTGRES_DSN"), MaxOpenConns: 10, Brokers: []string{"localhost:9092"},
		GroupID: service, HTTPAddr: ":8080"}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(cfg, log); err != nil {
		log.Error("the service did not start", "error", err)
		os.Exit(1)
	}
}

func run(cfg Config, log Logger) error {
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
}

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
