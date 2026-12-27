package upload

import (
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestNextcloudUploadConflictFailureCodeUsesClosedFallback(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{name: "dav conflict", err: nextcloud.ErrDAVConflict, want: "nextcloud.upload.conflict.targeted_reconcile"},
		{name: "dav changed", err: nextcloud.ErrDAVPrecondition, want: "nextcloud.upload.changed.targeted_reconcile"},
		{name: "source conflict", err: source.ErrConflict, want: "nextcloud.upload.conflict.targeted_reconcile"},
		{name: "source changed", err: source.ErrChanged, want: "nextcloud.upload.changed.targeted_reconcile"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, ok := nextcloudUploadConflictFailureCode(test.err)
			if !ok || got != test.want {
				t.Fatalf("nextcloudUploadConflictFailureCode() = %q/%t, want %q/true", got, ok, test.want)
			}
			if strings.Contains(got, "/") || strings.Contains(got, " ") {
				t.Fatalf("failure code contains unbounded detail: %q", got)
			}
		})
	}
	if _, ok := nextcloudUploadConflictFailureCode(errors.New("private remote response")); ok {
		t.Fatal("unclassified error unexpectedly became terminal conflict")
	}
}
