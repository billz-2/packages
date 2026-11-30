// Package tasksprom implements tasks.Metrics with Prometheus.
package tasksprom

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

type Metrics struct {
	started   prometheus.Counter
	abandoned *prometheus.CounterVec
}

// New registers the metrics of the post-commit tasks under namespace in reg. A collector already registered
// there is reused, so that a second Runner of the process reports to the same series.
func New(reg prometheus.Registerer, namespace string) (*Metrics, error) {
	m := &Metrics{
		started: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "background_tasks_started_total",
			Help:      "Post-commit tasks started.",
		}),
		abandoned: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "background_tasks_abandoned_total",
			Help: "Post-commit tasks that did not finish, by reason: panic (recovered), drain_timeout (still " +
				"running at the end of the drain) or refused (came after the drain, not started).",
		}, []string{"reason"}),
	}

	var err error
	m.started, err = register(reg, m.started)
	if err == nil {
		m.abandoned, err = register(reg, m.abandoned)
	}
	if err != nil {
		return nil, err
	}

	return m, nil
}

func register[C prometheus.Collector](reg prometheus.Registerer, c C) (C, error) {
	err := reg.Register(c)

	var registered prometheus.AlreadyRegisteredError
	if errors.As(err, &registered) {
		existing, ok := registered.ExistingCollector.(C)
		if !ok {
			return c, err
		}

		return existing, nil
	}

	return c, err
}

func (m *Metrics) Started() { m.started.Inc() }

func (m *Metrics) Panicked() { m.abandoned.WithLabelValues("panic").Inc() }

func (m *Metrics) Refused() { m.abandoned.WithLabelValues("refused").Inc() }

func (m *Metrics) Abandoned(n int) { m.abandoned.WithLabelValues("drain_timeout").Add(float64(n)) }
