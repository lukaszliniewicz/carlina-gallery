package derivativepublication

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

type recordingTx struct {
	query string
	args  []any
	err   error
}

func (tx *recordingTx) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	tx.query, tx.args = query, args
	return pgconn.CommandTag{}, tx.err
}

func TestNotifyUsesStaticChannelAndEmptyPayload(t *testing.T) {
	t.Parallel()
	tx := &recordingTx{}
	if err := Notify(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	if tx.query != "SELECT pg_notify($1, '')" || len(tx.args) != 1 || tx.args[0] != Channel {
		t.Fatalf("unexpected notify call: %q %#v", tx.query, tx.args)
	}
}

func TestNotifyReturnsTransactionFailure(t *testing.T) {
	t.Parallel()
	want := errors.New("closed")
	if err := Notify(context.Background(), &recordingTx{err: want}); !errors.Is(err, want) {
		t.Fatalf("Notify() error = %v, want wrapped %v", err, want)
	}
}
