//go:build integration

package jobs

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestWorkersHearOfUrgentJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repository, err := New(pool, Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, arguments ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement, arguments...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(queue string, priority int16) string {
		t.Helper()
		added, err := repository.Enqueue(ctx, EnqueueRequest{Queue: queue, Kind: "test.urgent", Priority: priority})
		if err != nil {
			t.Fatal(err)
		}
		return added.Job.ID
	}

	listener, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Release()
	if _, err := listener.Exec(ctx, `LISTEN carlina_jobs`); err != nil {
		t.Fatal(err)
	}
	waiting := add("one", 849)
	add("two", 850)
	exec(`UPDATE carlina.jobs SET priority = 900 WHERE job_id = $1::uuid`, waiting)
	exec(`UPDATE carlina.jobs SET state = 'waiting' WHERE job_id = $1::uuid`, waiting)
	exec(`UPDATE carlina.jobs SET progress = '{"done": 1}' WHERE job_id = $1::uuid`, waiting)
	exec(`NOTIFY carlina_jobs, 'its original is there'`)
	exec(`UPDATE carlina.jobs SET state = 'queued' WHERE job_id = $1::uuid`, waiting)
	exec(`UPDATE carlina.jobs SET available_at = clock_timestamp() + interval '1 hour' WHERE job_id = $1::uuid`, waiting)
	exec(`NOTIFY carlina_jobs, 'it has another hour'`)
	exec(`UPDATE carlina.jobs SET available_at = clock_timestamp() WHERE job_id = $1::uuid`, waiting)
	exec(`NOTIFY carlina_jobs, 'end'`)
	var heard []string
	for !slices.Contains(heard, "end") {
		notice, err := listener.Conn().WaitForNotification(ctx)
		if err != nil {
			t.Fatal(err)
		}
		heard = append(heard, notice.Payload)
	}
	if want := []string{"two", "one", "its original is there", "one", "it has another hour", "one", "end"}; !slices.Equal(heard, want) {
		t.Errorf("the database says %q, want %q", heard, want)
	}

	urgent := repository.Urgent(ctx, "three")
	for listening := 0; listening < 2; time.Sleep(10 * time.Millisecond) {
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'idle' AND query = 'LISTEN carlina_jobs'`).Scan(&listening); err != nil {
			t.Fatal(err)
		}
		listening++ // The connection from above has asked something else since.
	}
	add("two", 900)
	add("three", 900)
	select {
	case <-urgent:
	case <-ctx.Done():
		t.Fatal("the worker has not heard of its job")
	}
	add("two", 900)
	exec(`NOTIFY carlina_jobs, 'end'`)
	for {
		notice, err := listener.Conn().WaitForNotification(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if notice.Payload == "end" {
			break
		}
	}
	select {
	case <-urgent:
		t.Error("the worker has heard of a job for another one")
	default:
	}
}
