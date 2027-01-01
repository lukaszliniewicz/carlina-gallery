package previews

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// JobKind is the kind of the jobs in the media queue that make previews.
const JobKind = "media.preview"

// Priorities of preview jobs. Reading a new photo comes first, with 1000.
const (
	PriorityOpen int16 = 900 // somebody looks at the picture
	PriorityNext int16 = 850 // the neighbours of an open photo
	PriorityNew  int16 = 300 // a photo that was just imported
	PriorityAI   int16 = 150 // an analysis waits for it
	PriorityRest int16 = 100 // the rest of the library, and whatever else has a Backlog
)

// MaximumRequest is how many photos one request may name. It bounds how many jobs
// one statement locks.
const MaximumRequest = 200

// State says what the queue does for a photo.
type State string

const (
	Waiting State = "waiting"
	Making  State = "making"
	Failed  State = "failed"
)

// jobPayload is what a job is asked for. Flags are only added while a job
// exists, so two requests for the same photo never take anything from each other.
type jobPayload struct {
	AssetID string `json:"asset_id"`
	Large   bool   `json:"large,omitempty"`
	Full    bool   `json:"full,omitempty"`
	// Again asks for new pictures even if there are some of the current round.
	Again bool `json:"again,omitempty"`
}

// payloadFor asks for the pictures up to this size. Every photo gets a small and a medium
// one in any case.
func payloadFor(upTo media.PreviewSize) jobPayload {
	return jobPayload{Large: upTo == media.PreviewLarge || upTo == media.PreviewFull, Full: upTo == media.PreviewFull}
}

// FailedSQL is true for a photo whose previews could not be made. The query
// around it calls the photo asset and its current revision revision.
const FailedSQL = `EXISTS (
	SELECT FROM carlina.jobs AS job
	WHERE job.idempotency_key = 'preview:' || asset.asset_id AND job.state = 'dead' AND job.finished_at > revision.created_at)`

// Request asks for the previews of up to 200 photos, up to the given size, and says what
// the queue does for each of them. A photo that is missing in the answer has no previews,
// for example because it is in the trash. A photo whose previews could not be
// made stays failed until MakeAgain or RetryFailed is called.
func Request(
	ctx context.Context, transaction pgx.Tx, assetIDs []string, upTo media.PreviewSize, priority int16,
) (map[string]State, error) {
	return request(ctx, transaction, assetIDs, payloadFor(upTo), priority, false)
}

// MakeAgain asks for new previews of photos that already have some, and gives
// photos whose previews could not be made another chance.
func MakeAgain(ctx context.Context, transaction pgx.Tx, assetIDs []string) (map[string]State, error) {
	return request(ctx, transaction, assetIDs, jobPayload{Again: true}, PriorityOpen, true)
}

// request locks the jobs in the order of the photo IDs, so that two requests
// cannot block each other. A job that failed for an older revision of a photo
// does not count.
func request(
	ctx context.Context, transaction pgx.Tx, assetIDs []string, wanted jobPayload, priority int16, revive bool,
) (map[string]State, error) {
	if len(assetIDs) > MaximumRequest {
		return nil, fmt.Errorf("request previews: more than %d photos", MaximumRequest)
	}
	flags, err := json.Marshal(wanted)
	if err != nil {
		return nil, fmt.Errorf("encode preview request: %w", err)
	}
	rows, err := transaction.Query(ctx, `
		WITH wanted AS (
			SELECT asset_id, min(position) AS position
			FROM unnest($1::uuid[]) WITH ORDINALITY AS given (asset_id, position)
			GROUP BY asset_id
		), photo AS (
			SELECT asset.asset_id, wanted.position, job.state AS job_state,
				job.state IS NOT DISTINCT FROM 'dead' AND job.finished_at > revision.created_at AND NOT $4 AS failed
			FROM wanted
			JOIN `+currentPhoto+` ON asset.asset_id = wanted.asset_id
			LEFT JOIN carlina.jobs AS job ON job.idempotency_key = 'preview:' || wanted.asset_id
			WHERE `+mayHavePreviews+`
		), requested AS (
			INSERT INTO carlina.jobs AS job (queue, kind, idempotency_key, priority, payload, available_at)
			SELECT 'media', '`+JobKind+`', 'preview:' || asset_id, $3::smallint,
				$2::jsonb || jsonb_build_object('asset_id', asset_id),
				-- Photos of one request are made in the order in which they were given. What
				-- somebody looks at now comes before what they have scrolled past, so for
				-- them the time runs backwards.
				CASE WHEN $3::smallint < $5::smallint THEN statement_timestamp() ELSE timestamptz '2000-01-01Z' - (statement_timestamp() - timestamptz '2000-01-01Z') END
					+ position * interval '1 microsecond'
			FROM photo WHERE NOT failed
			ORDER BY asset_id
			ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO UPDATE
			SET payload = job.payload || excluded.payload,
				priority = CASE WHEN job.finished_at IS NULL THEN greatest(job.priority, excluded.priority) ELSE excluded.priority END,
				available_at = CASE WHEN job.finished_at IS NULL THEN least(job.available_at, excluded.available_at) ELSE excluded.available_at END,
				state = CASE WHEN job.finished_at IS NULL THEN job.state ELSE 'queued' END,
				failure_count = CASE WHEN job.finished_at IS NULL THEN job.failure_count ELSE 0 END,
				cancel_requested_at = CASE WHEN job.finished_at IS NULL THEN job.cancel_requested_at END,
				last_error_code = CASE WHEN job.finished_at IS NULL THEN job.last_error_code END,
				last_error_message = CASE WHEN job.finished_at IS NULL THEN job.last_error_message END,
				finished_at = NULL,
				updated_at = statement_timestamp()
			-- Pages ask again and again while they wait. That must not write every time.
			WHERE job.finished_at IS NOT NULL OR job.priority < excluded.priority
			   OR NOT job.payload @> excluded.payload
			   OR (job.state = 'queued' AND job.available_at > excluded.available_at + interval '3 seconds')
		)
		SELECT asset_id::text, CASE WHEN failed THEN 'failed' WHEN job_state = 'running' THEN 'making' ELSE 'waiting' END
		FROM photo`, assetIDs, flags, priority, revive, PriorityNext)
	if err != nil {
		return nil, fmt.Errorf("request previews: %w", err)
	}
	states := make(map[string]State, len(assetIDs))
	var assetID string
	var state State
	if _, err := pgx.ForEachRow(rows, []any{&assetID, &state}, func() error {
		states[assetID] = state
		return nil
	}); err != nil {
		return nil, fmt.Errorf("request previews: %w", err)
	}
	return states, nil
}

// missing lists the pictures that a photo still needs. have holds every picture that
// exists.
func missing(have map[media.PreviewSize]made, wanted jobPayload, chosen Settings) []media.PreviewSize {
	needed := []media.PreviewSize{media.PreviewSmall, media.PreviewMedium}
	if _, exists := have[media.PreviewLarge]; exists || wanted.Large || chosen.LargeInAdvance {
		needed = append(needed, media.PreviewLarge)
	}
	if _, exists := have[media.PreviewFull]; wanted.Full || exists && wanted.Again {
		needed = append(needed, media.PreviewFull)
	}
	sizes := needed[:0]
	for _, size := range needed {
		if picture, exists := have[size]; !exists || chosen.again(size, picture) || wanted.Again {
			sizes = append(sizes, size)
		}
	}
	return sizes
}
