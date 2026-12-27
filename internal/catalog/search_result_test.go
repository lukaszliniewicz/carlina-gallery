package catalog

import (
	"encoding/base64"
	"testing"
)

func TestSearchResultCursorIsOpaqueAndStrictlyBound(t *testing.T) {
	t.Parallel()
	scope := SearchResultPageScope{ResultID: "00000000-0000-4000-8000-000000000001", SelectorDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	digest := searchResultCursorDigest(scope)
	cursor := encodeSearchResultCursor(searchResultCursor{Version: searchResultCursorVersion, Digest: digest, Ordinal: 17})
	decoded, err := decodeSearchResultCursor(cursor, digest)
	if err != nil || decoded == nil || decoded.Ordinal != 17 {
		t.Fatalf("decodeSearchResultCursor() = %+v, %v", decoded, err)
	}
	if _, err := decodeSearchResultCursor(cursor, searchResultCursorDigest(SearchResultPageScope{ResultID: scope.ResultID, SelectorDigest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"})); err == nil {
		t.Fatal("cursor accepted a different selector scope")
	}
	for _, value := range []string{
		"not-base64",
		" " + cursor,
		encodeSearchResultCursor(searchResultCursor{Version: 1, Digest: digest, Ordinal: 0}),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"d":"` + digest + `","o":17,"asset_id":"private"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"d":"` + digest + `","o":17}{}`)),
		base64.RawURLEncoding.EncodeToString([]byte{0xff}),
	} {
		if _, err := decodeSearchResultCursor(value, digest); err == nil {
			t.Fatalf("decodeSearchResultCursor(%q) error = nil", value)
		}
	}
}
