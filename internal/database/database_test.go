package database

import (
	"context"
	"strings"
	"testing"
)

func TestOpenRejectsMissingAndInvalidURLWithoutEchoingIt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		databaseURL string
		want        string
	}{
		{name: "missing", databaseURL: "", want: "required"},
		{name: "invalid", databaseURL: "://secret-value", want: "invalid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := Open(context.Background(), test.databaseURL, PoolSettings{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want containing %q", err, test.want)
			}
			if strings.Contains(err.Error(), "secret-value") {
				t.Fatalf("error %q exposes the database URL", err)
			}
		})
	}
}

func TestHealthProbeRejectsNilPool(t *testing.T) {
	t.Parallel()

	if err := (HealthProbe{}).Ping(context.Background()); err == nil {
		t.Fatal("Ping() error = nil, want missing pool error")
	}
}
