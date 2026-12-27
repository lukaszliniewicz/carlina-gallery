//go:build !linux

package setupapply

import "context"

func convergePostgreSQL(context.Context, InitialPlan) (PostgreSQLResult, error) {
	return PostgreSQLResult{}, ErrUnsupported
}
