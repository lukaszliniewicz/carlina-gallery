package jobs

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// listenAgainAfter is the pause after the connection of Urgent was lost.
const listenAgainAfter = 10 * time.Second

// Urgent says when there may be a job in the queue that somebody waits for. It can miss
// one while the database is away, so a worker also has to look by itself. It uses a
// connection of its own, because it needs it all the time.
func (repository *Repository) Urgent(ctx context.Context, queue string) <-chan struct{} {
	urgent := make(chan struct{}, 1)
	go func() {
		for ctx.Err() == nil {
			_ = repository.listen(ctx, queue, urgent) // Without it, everything takes a little longer.
			select {
			case <-ctx.Done():
			case <-time.After(listenAgainAfter):
			}
		}
	}()
	return urgent
}

func (repository *Repository) listen(ctx context.Context, queue string, urgent chan<- struct{}) error {
	connection, err := pgx.ConnectConfig(ctx, repository.pool.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer connection.Close(context.WithoutCancel(ctx)) //nolint:errcheck // Nothing is left to be done.
	if _, err := connection.Exec(ctx, `LISTEN carlina_jobs`); err != nil {
		return err
	}
	for {
		job, err := connection.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if job.Payload == queue {
			select {
			case urgent <- struct{}{}:
			default: // The worker has not looked since the last one.
			}
		}
	}
}
