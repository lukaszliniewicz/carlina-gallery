package setupapply

import "context"

// PostgreSQLResult is the closed, redacted result of converging the fixed
// generation-zero PostgreSQL role, database, and required extensions. It
// deliberately exposes neither connection details nor database diagnostics.
type PostgreSQLResult struct {
	Role             Status
	Database         Status
	VectorExtension  Status
	PostGISExtension Status
}

// ConvergePostgreSQL establishes the fixed PostgreSQL role, database, vector,
// and PostGIS extensions from a sealed initial plan. Setup composition calls
// it only after authority genesis, read-only infrastructure qualification, and
// exact service identity convergence. This function intentionally does not
// install packages, edit PostgreSQL configuration, run migrations, or manage
// credentials and services.
func ConvergePostgreSQL(ctx context.Context, plan InitialPlan) (PostgreSQLResult, error) {
	return convergePostgreSQL(ctx, plan)
}
