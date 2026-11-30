package tasksprom_test

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/billz-2/packages/delivery/tasks"
	"github.com/billz-2/packages/delivery/tasks/tasksprom"
)

var _ tasks.Metrics = (*tasksprom.Metrics)(nil)

// The names are inventory's, so that its dashboards and alerts read a second service the same way.
func TestTasksprom_KeepsTheMetricNames(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := tasksprom.New(reg, "billz_order_service")
	require.NoError(t, err)
	again, err := tasksprom.New(reg, "billz_order_service")
	require.NoError(t, err, "a second Runner reuses the collectors")

	m.Started()
	again.Started()
	m.Panicked()
	m.Refused()
	m.Abandoned(3)

	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP billz_order_service_background_tasks_abandoned_total Post-commit tasks that did not finish, by reason: panic (recovered), drain_timeout (still running at the end of the drain) or refused (came after the drain, not started).
# TYPE billz_order_service_background_tasks_abandoned_total counter
billz_order_service_background_tasks_abandoned_total{reason="drain_timeout"} 3
billz_order_service_background_tasks_abandoned_total{reason="panic"} 1
billz_order_service_background_tasks_abandoned_total{reason="refused"} 1
# HELP billz_order_service_background_tasks_started_total Post-commit tasks started.
# TYPE billz_order_service_background_tasks_started_total counter
billz_order_service_background_tasks_started_total 2
`)))
}
