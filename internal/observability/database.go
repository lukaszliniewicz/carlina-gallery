package observability

import (
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// RegisterDatabasePool collects in-memory pool counters only; collection cannot
// issue queries or acquire a connection. One pool belongs to each registry.
func (r *Registry) RegisterDatabasePool(pool *pgxpool.Pool) error {
	if r == nil || pool == nil {
		return nil
	}
	gauges := []struct {
		name, help string
		value      func() float64
	}{
		{"total", "Total pool connections.", func() float64 { return float64(pool.Stat().TotalConns()) }},
		{"idle", "Idle pool connections.", func() float64 { return float64(pool.Stat().IdleConns()) }},
		{"acquired", "Acquired pool connections.", func() float64 { return float64(pool.Stat().AcquiredConns()) }},
		{"max", "Maximum pool connections.", func() float64 { return float64(pool.Stat().MaxConns()) }},
	}
	var registered []prometheus.Collector
	register := func(collector prometheus.Collector) error {
		if err := r.registerer.Register(collector); err != nil {
			for _, previous := range registered {
				r.registerer.Unregister(previous)
			}
			return fmt.Errorf("register database pool metrics failed")
		}
		registered = append(registered, collector)
		return nil
	}
	for _, metric := range gauges {
		if err := register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "carlina_database_pool_" + metric.name + "_connections", Help: metric.help}, metric.value)); err != nil {
			return err
		}
	}
	for _, metric := range []struct {
		name, help string
		value      func() float64
	}{
		{"acquisitions_total", "Successful pool acquisitions.", func() float64 { return float64(pool.Stat().AcquireCount()) }},
		{"cancelled_acquisitions_total", "Cancelled pool acquisitions.", func() float64 { return float64(pool.Stat().CanceledAcquireCount()) }},
		{"acquire_duration_seconds_total", "Cumulative successful pool acquisition duration.", func() float64 { return pool.Stat().AcquireDuration().Seconds() }},
	} {
		if err := register(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "carlina_database_pool_" + metric.name, Help: metric.help}, metric.value)); err != nil {
			return err
		}
	}
	return nil
}
