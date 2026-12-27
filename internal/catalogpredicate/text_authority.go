package catalogpredicate

import "strconv"

// TextAuthorityWitness is private current authority for one selected library.
// Text and model-tag predicates depend on effective analysis, current taxonomy labels, and
// user-tag projection changes (including review branch and human-media rules).
// It is carried only into query/cursor digests, never a public result document.
type TextAuthorityWitness struct {
	LibraryID          string
	AnalysisGeneration int64
	TaxonomyGeneration int64
	TagGeneration      int64
}

func (witness TextAuthorityWitness) DigestParts() []string {
	return []string{"catalog-text-authority-witness-v1", witness.LibraryID,
		strconv.FormatInt(witness.AnalysisGeneration, 10),
		strconv.FormatInt(witness.TaxonomyGeneration, 10),
		strconv.FormatInt(witness.TagGeneration, 10)}
}
