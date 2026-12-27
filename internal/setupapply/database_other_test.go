//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestConvergePostgreSQLFailsClosedOffLinux(t *testing.T) {
	result, err := ConvergePostgreSQL(context.Background(), InitialPlan{})
	if result != (PostgreSQLResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ConvergePostgreSQL() = %#v, %v", result, err)
	}
}
