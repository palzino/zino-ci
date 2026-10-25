// Copied from zinohub/internal/observability @ dbdf16fcdbc31f2db4dc1c2be735a1706bd70aba. Port changes upstream and copy; do not edit in place.
package observability

import (
	"context"
	"database/sql"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

var (
	dbMetricsOnce sync.Once
	dbMu          sync.RWMutex
	observedDB    *sql.DB

	dbPoolConnectionsMax   metric.Int64ObservableGauge
	dbPoolConnectionsOpen  metric.Int64ObservableGauge
	dbPoolConnectionsInUse metric.Int64ObservableGauge
)

// RegisterDBPoolMetrics observes sql.DB pool stats (ZinoHub-compatible names).
func RegisterDBPoolMetrics(db *sql.DB) {
	if db == nil {
		return
	}

	dbMu.Lock()
	observedDB = db
	dbMu.Unlock()

	dbMetricsOnce.Do(func() {
		meter := otel.Meter(MeterName)

		dbPoolConnectionsMax, _ = meter.Int64ObservableGauge(
			"db.pool.connections.max",
			metric.WithDescription("Configured maximum open DB connections."),
		)
		dbPoolConnectionsOpen, _ = meter.Int64ObservableGauge(
			"db.pool.connections.open",
			metric.WithDescription("Current number of open DB connections."),
		)
		dbPoolConnectionsInUse, _ = meter.Int64ObservableGauge(
			"db.pool.connections.in_use",
			metric.WithDescription("Current number of in-use DB connections."),
		)

		observables := []metric.Observable{
			dbPoolConnectionsMax,
			dbPoolConnectionsOpen,
			dbPoolConnectionsInUse,
		}
		filtered := make([]metric.Observable, 0, len(observables))
		for _, o := range observables {
			if o != nil {
				filtered = append(filtered, o)
			}
		}
		if len(filtered) == 0 {
			return
		}

		_, _ = meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
			dbMu.RLock()
			db := observedDB
			dbMu.RUnlock()
			if db == nil {
				return nil
			}

			stats := db.Stats()
			if dbPoolConnectionsMax != nil {
				o.ObserveInt64(dbPoolConnectionsMax, int64(stats.MaxOpenConnections))
			}
			if dbPoolConnectionsOpen != nil {
				o.ObserveInt64(dbPoolConnectionsOpen, int64(stats.OpenConnections))
			}
			if dbPoolConnectionsInUse != nil {
				o.ObserveInt64(dbPoolConnectionsInUse, int64(stats.InUse))
			}
			return nil
		}, filtered...)
	})
}
