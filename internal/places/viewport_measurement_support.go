//go:build integration && scale

package places

// NormalizeViewportQueryForMeasurement exposes the existing private query
// normalization to the opt-in measurement test package. This file is included
// only in the integration/scale test build; it is not part of the service
// binary or its runtime API.
func NormalizeViewportQueryForMeasurement(query ViewportQuery) (ViewportQuery, error) {
	return normalizeQuery(query)
}

// BuildViewportQueryForMeasurement exposes the existing authorized SQL
// builder to the opt-in measurement test package. It keeps EXPLAIN tied to the
// exact same statement and arguments as the repository query.
func BuildViewportQueryForMeasurement(scope Scope, query ViewportQuery) (string, []any, error) {
	return buildViewportQuery(scope, query)
}
