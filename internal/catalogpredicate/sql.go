package catalogpredicate

import (
	"fmt"
	"strings"
	"time"
)

// SQLReferences are trusted query-builder references and fixed argument
// positions. They are never browser input. Keeping them explicit makes this
// lowering reusable by Timeline, Folders, and future Places issuance without
// coupling the predicate grammar to a database package.
type SQLReferences struct {
	Filename        string
	Capture         string
	Asset           string
	Revision        string
	Library         string
	UserArgument    int
	LibraryArgument int
}

// CompiledSQL is a bounded parameterized lowering of a normalized expression.
// CTEs are injected by the caller into its already-authorized query relation.
type CompiledSQL struct {
	CTEs      string
	Predicate string
	Arguments []any
}
type expressionTagPredicate struct {
	clauseOrdinal    int
	predicateOrdinal int
	matchKind        string
	argument         int
}

// CompileExpression compiles an OR-of-AND expression without interpolating
// predicate values. Invalid expressions, placeholder positions, or trusted
// references return an error so callers can fail closed deliberately.
func CompileExpression(expression *Expression, firstArgument int, references SQLReferences) (CompiledSQL, error) {
	if expression == nil {
		return CompiledSQL{}, nil
	}
	if firstArgument <= 0 {
		return CompiledSQL{}, fmt.Errorf("catalog expression SQL first argument")
	}
	filters, err := LowerExpression(*expression)
	if err != nil {
		return CompiledSQL{}, err
	}
	if err := validateExpressionSQLReferences(filters, firstArgument, references); err != nil {
		return CompiledSQL{}, err
	}
	argument := firstArgument
	compiled := CompiledSQL{Arguments: make([]any, 0, maxExpressionLeaves)}
	clauses := make([]string, 0, len(filters))
	tags := make([]expressionTagPredicate, 0, maxExpressionLeaves)
	for clauseIndex, filter := range filters {
		conditions := make([]string, 0, expressionClauseLeaves(ExpressionClause{FilenameTerms: filter.FilenameTerms, CaptureAfter: filter.CaptureAfter, CaptureBefore: filter.CaptureBefore, TagIDs: filter.ExactTagNodeIDs, TagBranchIDs: filter.TagBranchNodeIDs}))
		patterns := FilenameLikePatterns(filter)
		for _, pattern := range patterns[:len(filter.FilenameTerms)] {
			conditions = append(conditions, fmt.Sprintf("lower(normalize(%s, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\\'", references.Filename, argument))
			compiled.Arguments = append(compiled.Arguments, pattern)
			argument++
		}
		if filter.CaptureAfter != nil {
			conditions = append(conditions, fmt.Sprintf("%s >= $%d::timestamptz", references.Capture, argument))
			compiled.Arguments = append(compiled.Arguments, nullableTime(filter.CaptureAfter))
			argument++
		}
		if filter.CaptureBefore != nil {
			conditions = append(conditions, fmt.Sprintf("%s < $%d::timestamptz", references.Capture, argument))
			compiled.Arguments = append(compiled.Arguments, nullableTime(filter.CaptureBefore))
			argument++
		}
		predicateOrdinal := 0
		for _, tagID := range filter.ExactTagNodeIDs {
			predicateOrdinal++
			tags = append(tags, expressionTagPredicate{clauseOrdinal: clauseIndex + 1, predicateOrdinal: predicateOrdinal, matchKind: "exact", argument: argument})
			compiled.Arguments = append(compiled.Arguments, tagID)
			argument++
		}
		for _, tagID := range filter.TagBranchNodeIDs {
			predicateOrdinal++
			tags = append(tags, expressionTagPredicate{clauseOrdinal: clauseIndex + 1, predicateOrdinal: predicateOrdinal, matchKind: "branch", argument: argument})
			compiled.Arguments = append(compiled.Arguments, tagID)
			argument++
		}
		if predicateOrdinal > 0 {
			conditions = append(conditions, fmt.Sprintf(`EXISTS (
				SELECT 1
				FROM expression_clause_tag_matches AS expression_tag_match
				WHERE expression_tag_match.clause_ordinal = %d
				  AND expression_tag_match.asset_id = %s
				  AND expression_tag_match.library_id = %s
			)`, clauseIndex+1, references.Asset, references.Library))
		}
		clauses = append(clauses, "("+strings.Join(conditions, "\n\t\t  AND ")+")")
	}
	compiled.Predicate = "\n\t  AND (" + strings.Join(clauses, "\n\t\tOR ") + ")"
	compiled.CTEs = expressionTagCTEs(tags, references.UserArgument, references.LibraryArgument)
	return compiled, nil
}

func validateExpressionSQLReferences(filters []Filter, firstArgument int, references SQLReferences) error {
	hasTags := false
	predicateValues := 0
	for _, filter := range filters {
		predicateValues += len(filter.FilenameTerms) + len(filter.ExactTagNodeIDs) + len(filter.TagBranchNodeIDs)
		if filter.CaptureAfter != nil {
			predicateValues++
		}
		if filter.CaptureBefore != nil {
			predicateValues++
		}
		if len(filter.FilenameTerms) > 0 && references.Filename == "" {
			return fmt.Errorf("catalog expression SQL filename reference")
		}
		if (filter.CaptureAfter != nil || filter.CaptureBefore != nil) && references.Capture == "" {
			return fmt.Errorf("catalog expression SQL capture reference")
		}
		if filter.HasTagPredicates() {
			hasTags = true
			if references.Asset == "" || references.Library == "" || references.UserArgument <= 0 || references.LibraryArgument <= 0 || references.UserArgument == references.LibraryArgument {
				return fmt.Errorf("catalog expression SQL tag authority references")
			}
		}
	}
	if hasTags {
		for position := firstArgument; position < firstArgument+predicateValues; position++ {
			if position == references.UserArgument || position == references.LibraryArgument {
				return fmt.Errorf("catalog expression SQL predicate argument overlaps authority")
			}
		}
	}
	return nil
}

// ExpressionArguments is the value-only companion for callers which already
// own a fixed SQL layout and need no SQL lowering (for example Folder binds).
func ExpressionArguments(expression *Expression) ([]any, error) {
	if expression == nil {
		return nil, nil
	}
	filters, err := LowerExpression(*expression)
	if err != nil {
		return nil, err
	}
	arguments := make([]any, 0, maxExpressionLeaves)
	for _, filter := range filters {
		patterns := FilenameLikePatterns(filter)
		for _, pattern := range patterns[:len(filter.FilenameTerms)] {
			arguments = append(arguments, pattern)
		}
		if filter.CaptureAfter != nil {
			arguments = append(arguments, nullableTime(filter.CaptureAfter))
		}
		if filter.CaptureBefore != nil {
			arguments = append(arguments, nullableTime(filter.CaptureBefore))
		}
		for _, tagID := range filter.ExactTagNodeIDs {
			arguments = append(arguments, tagID)
		}
		for _, tagID := range filter.TagBranchNodeIDs {
			arguments = append(arguments, tagID)
		}
	}
	return arguments, nil
}

func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC()
}

func expressionTagCTEs(predicates []expressionTagPredicate, userArgument, libraryArgument int) string {
	if len(predicates) == 0 {
		return ""
	}
	values := make([]string, 0, len(predicates))
	for _, predicate := range predicates {
		values = append(values, fmt.Sprintf("(%d, %d, '%s'::text, $%d::uuid)", predicate.clauseOrdinal, predicate.predicateOrdinal, predicate.matchKind, predicate.argument))
	}
	return fmt.Sprintf(`expression_tag_predicates(clause_ordinal, predicate_ordinal, match_kind, node_id) AS (
	VALUES %s
),
expression_tag_scope AS (
	SELECT membership.library_id
	FROM carlina.library_memberships AS membership
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	WHERE membership.user_id = $%d::uuid AND membership.state = 'active'
	  AND (cardinality($%d::text[]) = 0 OR membership.library_id::text = ANY($%d::text[]))
),
expression_tag_tags AS MATERIALIZED (
	SELECT predicate.clause_ordinal, predicate.predicate_ordinal, predicate.node_id AS tag_id
	FROM expression_tag_predicates AS predicate
	UNION
	SELECT predicate.clause_ordinal, predicate.predicate_ordinal, below.node_id
	FROM expression_tag_predicates AS predicate
	JOIN carlina.active_tags AS below ON predicate.match_kind = 'branch' AND predicate.node_id = ANY(below.ancestors)
	UNION
	SELECT predicate.clause_ordinal, predicate.predicate_ordinal, below.keyword_id
	FROM expression_tag_predicates AS predicate
	JOIN carlina.file_keywords AS below ON predicate.match_kind = 'branch' AND below.ancestors @> ARRAY[predicate.node_id]
),
expression_tag_predicate_matches AS MATERIALIZED (
	SELECT tag.asset_id, asset.library_id, wanted.clause_ordinal, wanted.predicate_ordinal
	FROM expression_tag_tags AS wanted
	JOIN carlina.photo_tags AS tag ON tag.tag_id = wanted.tag_id AND tag.origin <> 'ai'
	JOIN carlina.assets AS asset ON asset.asset_id = tag.asset_id
	JOIN expression_tag_scope AS scope ON scope.library_id = asset.library_id
),
expression_clause_tag_matches AS MATERIALIZED (
	SELECT matched.asset_id, matched.library_id, matched.clause_ordinal
	FROM expression_tag_predicate_matches AS matched
	GROUP BY matched.asset_id, matched.library_id, matched.clause_ordinal
	HAVING count(DISTINCT matched.predicate_ordinal) = (
		SELECT count(*)
		FROM expression_tag_predicates AS required
		WHERE required.clause_ordinal = matched.clause_ordinal
	)
)`, strings.Join(values, ", "), userArgument, libraryArgument, libraryArgument)
}

func InjectCTEs(base, ctes string) string {
	if ctes == "" {
		return base
	}
	return strings.Replace(base, "WITH RECURSIVE ", "WITH RECURSIVE "+ctes+",\n", 1)
}
