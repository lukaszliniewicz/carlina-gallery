package catalog

import "github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"

// CatalogExpression remains a compatibility alias for the neutral v7
// predicate contract. The timeline and smart albums therefore retain
// their established public type and exact canonical encoding.
type CatalogExpression = catalogpredicate.Expression
type CatalogExpressionRoot = catalogpredicate.ExpressionRoot
type CatalogExpressionClause = catalogpredicate.ExpressionClause

const (
	CatalogExpressionVersion          = catalogpredicate.ExpressionVersion
	CatalogExpressionHasFilename      = catalogpredicate.ExpressionHasFilename
	CatalogExpressionHasCaptureBounds = catalogpredicate.ExpressionHasCaptureBounds
	CatalogExpressionHasTags          = catalogpredicate.ExpressionHasTags
	HasFilename                       = CatalogExpressionHasFilename
	HasCaptureBounds                  = CatalogExpressionHasCaptureBounds
	HasTags                           = CatalogExpressionHasTags
	maximumCatalogExpressionJSONBytes = catalogpredicate.MaxExpressionJSONBytes
)

var ErrInvalidCatalogExpression = catalogpredicate.ErrInvalidExpression

func NormalizeCatalogExpression(expression CatalogExpression) (CatalogExpression, error) {
	return catalogpredicate.NormalizeExpression(expression)
}
func CatalogExpressionDigest(expression CatalogExpression) (string, error) {
	return catalogpredicate.ExpressionDigest(expression)
}
