package catalog

import "github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"

type catalogExpressionSQL = catalogpredicate.CompiledSQL

// catalogExpressionCompiledSQL keeps the established catalog call shape while
// delegating bounded parameterized lowering to the neutral predicate package.
func catalogExpressionCompiledSQL(expression *CatalogExpression, firstArgument int, filename, capture, asset, revision, library string) catalogExpressionSQL {
	compiled, err := catalogpredicate.CompileExpression(expression, firstArgument, catalogpredicate.SQLReferences{
		Filename: filename, Capture: capture, Asset: asset, Revision: revision, Library: library,
		UserArgument: 1, LibraryArgument: 2,
	})
	if err != nil {
		return catalogExpressionSQL{Predicate: "\n\t  AND false"}
	}
	return compiled
}

func catalogExpressionInjectCTEs(base, ctes string) string {
	return catalogpredicate.InjectCTEs(base, ctes)
}

// catalogExpressionPredicateSQL is retained for focused compiler tests.
func catalogExpressionPredicateSQL(expression *CatalogExpression, firstArgument int, filename, capture, asset, revision, library string) (string, []any) {
	compiled := catalogExpressionCompiledSQL(expression, firstArgument, filename, capture, asset, revision, library)
	return compiled.CTEs + compiled.Predicate, compiled.Arguments
}

func catalogExpressionHasTags(expression *CatalogExpression) bool {
	return expression != nil && expression.FeatureMask()&CatalogExpressionHasTags != 0
}

func catalogExpressionDigestPart(expression *CatalogExpression) (string, error) {
	if expression == nil {
		return "", nil
	}
	digest, err := CatalogExpressionDigest(*expression)
	if err != nil {
		return "", err
	}
	return "catalog-filter-v7:" + digest, nil
}

func folderExpressionArguments(expression *CatalogExpression) []any {
	arguments, err := catalogpredicate.ExpressionArguments(expression)
	if err != nil {
		return nil
	}
	return arguments
}
