// Package previews keeps the pictures that the gallery shows instead of the
// originals. Every photo has a small and a medium one. The large one is made
// when somebody opens the photo, or for all photos if an administrator wants
// that.
//
// The pictures are made by jobs of one kind in the media queue, and a photo has
// at most one such job. A picture is shown until a better one takes its place.
package previews

import (
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

var (
	// ErrGone means that a photo no longer gets previews: it went to the trash,
	// has another revision, or lost its source.
	ErrGone = errors.New("the photo is no longer available")
	// ErrNotFound means that a preview does not exist or is not for this user.
	ErrNotFound = errors.New("preview not found")

	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

const (
	// currentPhoto and mayHavePreviews select the photos that get previews:
	// active, already read, and from a source that is still permitted.
	currentPhoto = `carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id AND current_revision_blob.library_id = revision.library_id`
	mayHavePreviews = `asset.state = 'active' AND revision.state = 'ready' AND ` + permitted
	// mayBeSeen is about pictures that exist. The trash shows them too.
	mayBeSeen = `revision.state = 'ready' AND current_revision_blob.state = 'available' AND ` + access.ListedAssetSourceVisibilitySQL
	permitted = `current_revision_blob.state = 'available' AND ` + access.CurrentAssetSourceVisibilitySQL
)

// Repository reads and writes everything about previews in the database.
type Repository struct {
	pool    *pgxpool.Pool
	jobs    *jobs.Repository
	records *settings.Records
}

func New(pool *pgxpool.Pool, queue *jobs.Repository) *Repository {
	return &Repository{pool: pool, jobs: queue, records: settings.NewRecords(pool)}
}

// Picture is one finished preview.
type Picture struct {
	ID     string
	Size   media.PreviewSize
	Width  int
	Height int
	Bytes  int64
	SHA256 string
	// Fingerprint says what the small preview shows, see media.Fingerprint.
	Fingerprint *uint64
}
