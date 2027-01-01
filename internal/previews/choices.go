package previews

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// Choices is what the settings for previews mean for this gallery.
type Choices struct {
	// Photos are those in the gallery and those that are found but not read yet, and
	// Ready those that have their previews.
	Photos int `json:"photos"`
	Ready  int `json:"ready"`
	// Measured says that the numbers come from enough photos of this gallery.
	Measured  bool     `json:"measured"`
	FreeBytes int64    `json:"free_bytes"`
	Choices   []Choice `json:"choices"`
}

// Choice is one of them.
type Choice struct {
	media.PreviewEncoding
	LargeInAdvance bool `json:"large_in_advance"`
	// Score and EncoderQuality are for people who want to know what is behind a name.
	Score          int `json:"score"`
	EncoderQuality int `json:"encoder_quality"`
	// Bytes and Seconds are for the previews of all photos, and MoreBytes is what these take
	// in addition to those that are there.
	Bytes     int64 `json:"bytes"`
	MoreBytes int64 `json:"more_bytes"`
	// AgainBytes is what it takes to make all previews again. The large ones that somebody
	// has opened are then made again as well, also without LargeInAdvance.
	AgainBytes int64 `json:"again_bytes"`
	Seconds    int64 `json:"seconds"`
	// OpensMS is how long somebody waits for a large preview, and FirstOpensMS the same
	// for one that has to be made first.
	OpensMS      int `json:"opens_ms"`
	FirstOpensMS int `json:"first_opens_ms"`
}

const (
	// enoughPhotos of a gallery say more about it than any table.
	enoughPhotos = 300
	// fewPhotos of it say as much as the table does. The files of two photos can differ
	// a lot.
	fewPhotos = 30

	// Previews come over a line with 20 Mbit/s, and a laptop needs 85 ms to show one.
	lineBytesPerSecond = 20e6 / 8
	screenSeconds      = 0.085
)

// usualBytes are the averages for the 37 photos with which encoderQualities of package
// media were chosen: from phones and cameras, with 1 to 60 megapixels.
var usualBytes = map[media.PreviewEncoding]map[media.PreviewSize]float64{
	{Format: media.PreviewJPEG, Quality: "libjpeg-85"}:          {media.PreviewSmall: 58e3, media.PreviewMedium: 115e3, media.PreviewLarge: 896e3},
	{Format: media.PreviewJPEG, Quality: media.QualityCompact}:  {media.PreviewLarge: 472e3},
	{Format: media.PreviewJPEG, Quality: media.QualityBalanced}: {media.PreviewSmall: 47e3, media.PreviewMedium: 91e3, media.PreviewLarge: 607e3},
	{Format: media.PreviewJPEG, Quality: media.QualityFine}:     {media.PreviewSmall: 62e3, media.PreviewMedium: 122e3, media.PreviewLarge: 837e3},
	{Format: media.PreviewJXL, Quality: media.QualityCompact}:   {media.PreviewLarge: 415e3},
	{Format: media.PreviewJXL, Quality: media.QualityBalanced}:  {media.PreviewSmall: 33e3, media.PreviewMedium: 67e3, media.PreviewLarge: 506e3},
	{Format: media.PreviewJXL, Quality: media.QualityFine}:      {media.PreviewSmall: 46e3, media.PreviewMedium: 95e3, media.PreviewLarge: 731e3},
}

// usual returns those averages also for a number between or beyond the measured ones. The
// size of a file grows by about the same factor with each step.
func usual(encoding media.PreviewEncoding, size media.PreviewSize) float64 {
	encoding = encoding.For(size)
	if encoding.Quality.OwnNumber() == 0 {
		return usualBytes[encoding][size]
	}
	lower, upper, part := encoding.Between(size)
	from := usualBytes[media.PreviewEncoding{Format: encoding.Format, Quality: lower}][size]
	to := usualBytes[media.PreviewEncoding{Format: encoding.Format, Quality: upper}][size]
	return from * math.Pow(to/from, part)
}

// The seconds for one photo at a time are those of an Intel Xeon E3-1245 v3 for JPEGs of
// 12 and 24 megapixels.
const (
	// newSeconds is for a photo that is read, with small and medium previews.
	newSeconds = 0.70
	// againSeconds is for the same previews of a photo that is in the gallery.
	againSeconds = 0.40
	// largeSeconds is what a large preview adds. The photo is then read with more pixels.
	largeSeconds = 0.64
	// JPEG XL adds these to the two small ones, and to a large one.
	jxlSeconds      = 0.06
	jxlLargeSeconds = 0.20
)

// gains is how much faster it goes with 1, 2, 4 and 6 photos at a time than with one.
// Nobody has measured more. The search for faces takes one at a time.
var (
	atOnceMeasured = []float64{1, 2, 4, 6}
	gains          = []float64{1, 1.8, 3.0, 3.4}
	gainsWithFaces = []float64{1, 1.75, 2.8, 3.15}
)

func gain(atOnce float64, searchFaces bool) float64 {
	measured := gains
	if searchFaces {
		measured = gainsWithFaces
	}
	for index := 1; index < len(measured); index++ {
		if from, to := atOnceMeasured[index-1], atOnceMeasured[index]; atOnce < to {
			part := max(atOnce-from, 0) / (to - from)
			return measured[index-1] + part*(measured[index]-measured[index-1])
		}
	}
	return measured[len(measured)-1]
}

// makingSeconds is what the previews of a photo take in addition to newSeconds or
// againSeconds.
func (choice Choice) makingSeconds() (seconds float64) {
	jxl := choice.Format == media.PreviewJXL
	if jxl {
		seconds += jxlSeconds
	}
	if choice.LargeInAdvance {
		seconds += largeSeconds
	}
	if jxl && choice.LargeInAdvance {
		seconds += jxlLargeSeconds
	}
	return seconds
}

// Choices says what each choice means. atOnce is how many photos are read at a time.
// With numbers, every number that somebody can choose is there as well. The one that applies
// is there anyway.
func (repository *Repository) Choices(ctx context.Context, atOnce int, searchFaces, numbers bool) (Choices, error) {
	chosen, err := repository.Settings(ctx)
	if err != nil {
		return Choices{}, fmt.Errorf("what the choices for previews mean: %w", err)
	}
	qualities := slices.Clone(media.Qualities)
	if numbers {
		for number := media.LowestQuality; number <= media.HighestQuality; number++ {
			qualities = append(qualities, media.OwnQuality(number))
		}
	} else if chosen.Quality.OwnNumber() > 0 {
		qualities = append(qualities, chosen.Quality)
	}
	var found Choices
	var slower float64
	var there map[media.PreviewSize]int
	scale, stored := map[media.PreviewSize]float64{}, map[media.PreviewSize]float64{}
	err = pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) (err error) {
		if there, err = readScale(ctx, transaction, scale, stored); err != nil {
			return err
		}
		if slower, err = readSpeed(ctx, transaction, searchFaces); err != nil {
			return err
		}
		found.Photos, err = countPhotos(ctx, transaction)
		return err
	})
	if err != nil {
		return Choices{}, fmt.Errorf("what the choices for previews mean: %w", err)
	}
	found.Ready = there[media.PreviewMedium]
	found.Measured = found.Ready >= enoughPhotos
	for _, format := range media.PreviewFormats {
		for _, quality := range qualities {
			for _, inAdvance := range []bool{false, true} {
				choice := Choice{PreviewEncoding: media.PreviewEncoding{Format: format, Quality: quality}, LargeInAdvance: inAdvance}
				choice.Score, choice.EncoderQuality = choice.PreviewEncoding.Score(), choice.PreviewEncoding.EncoderQuality()
				bytes := func(size media.PreviewSize) float64 { return scale[size] * usual(choice.PreviewEncoding, size) }
				each := bytes(media.PreviewSmall) + bytes(media.PreviewMedium)
				replaced := stored[media.PreviewSmall] + stored[media.PreviewMedium]
				opens := bytes(media.PreviewLarge)/lineBytesPerSecond + screenSeconds
				choice.OpensMS = int(1000 * opens)
				choice.FirstOpensMS = choice.OpensMS
				if inAdvance {
					each += bytes(media.PreviewLarge)
					replaced += stored[media.PreviewLarge]
				} else {
					first := choice
					first.LargeInAdvance = true
					choice.FirstOpensMS = int(1000 * (opens + slower*(againSeconds+first.makingSeconds())))
				}
				choice.Bytes = int64(float64(found.Photos) * each)
				choice.MoreBytes = max(0, choice.Bytes-int64(replaced))
				choice.AgainBytes = choice.Bytes
				if !inAdvance {
					choice.AgainBytes += int64(float64(there[media.PreviewLarge]) * bytes(media.PreviewLarge))
				}
				unread, ready := float64(max(found.Photos-found.Ready, 0)), float64(found.Ready)
				choice.Seconds = int64(math.Ceil(slower * (unread*(newSeconds+choice.makingSeconds())/gain(float64(atOnce), searchFaces) +
					ready*(againSeconds+choice.makingSeconds())/gain(float64(atOnce), false))))
				found.Choices = append(found.Choices, choice)
			}
		}
	}
	return found, nil
}

// countPhotos counts those that are there and those that are coming in. A photo whose
// details are still being read is among both. The jobs that read them are few, while
// asking every photo would take long.
func countPhotos(ctx context.Context, transaction pgx.Tx) (photos int, err error) {
	err = transaction.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM carlina.assets WHERE state = 'active' AND current_revision_id IS NOT NULL)
			- (SELECT count(*) FROM carlina.jobs AS job
				JOIN carlina.asset_revisions AS revision ON revision.inspection_job_id = job.job_id
				JOIN carlina.assets AS asset ON asset.asset_id = revision.asset_id AND asset.current_revision_id = revision.revision_id
				WHERE job.state IN ('queued', 'waiting', 'running') AND revision.state = 'pending_metadata' AND asset.state = 'active')
			+ (SELECT COALESCE(sum(waiting), 0) FROM carlina.source_bindings WHERE state = 'active')`).Scan(&photos)
	return photos, err
}

// Speed returns how many photos there are, and how many times as long as the computer of
// the numbers above this one needs for a photo.
func Speed(ctx context.Context, pool *pgxpool.Pool, searchFaces bool) (photos int, slower float64, err error) {
	err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) (err error) {
		if slower, err = readSpeed(ctx, transaction, searchFaces); err != nil {
			return err
		}
		photos, err = countPhotos(ctx, transaction)
		return err
	})
	if err != nil {
		return 0, 0, fmt.Errorf("how fast this computer is: %w", err)
	}
	return photos, slower, nil
}

// blend returns how many times as much as in the table something is in this gallery.
// Without photos that tell, it is otherwise.
func blend(photos int, times, otherwise float64) float64 {
	return (float64(photos)*times + fewPhotos*otherwise) / float64(photos+fewPhotos)
}

// readScale compares the files of the previews with the table, for each size. stored gets
// what they take, and photos how many there are.
func readScale(ctx context.Context, transaction pgx.Tx, scale, stored map[media.PreviewSize]float64) (photos map[media.PreviewSize]int, err error) {
	rows, err := transaction.Query(ctx, `
		SELECT preview.size, preview.format, preview.quality, count(*), sum(preview.byte_length)::float8
		FROM carlina.previews AS preview
		JOIN carlina.assets AS asset ON asset.asset_id = preview.asset_id AND asset.current_revision_id = preview.revision_id
		WHERE asset.state = 'active' AND preview.size <> 'full' GROUP BY 1, 2, 3`)
	if err != nil {
		return nil, err
	}
	photos = map[media.PreviewSize]int{}
	expected := map[media.PreviewSize]float64{}
	var size media.PreviewSize
	var encoding media.PreviewEncoding
	var count int
	var bytes float64
	if _, err := pgx.ForEachRow(rows, []any{&size, &encoding.Format, &encoding.Quality, &count, &bytes}, func() error {
		photos[size] += count
		stored[size] += bytes
		expected[size] += float64(count) * usual(encoding, size)
		return nil
	}); err != nil {
		return nil, err
	}
	otherwise := 1.0
	for _, size := range []media.PreviewSize{media.PreviewSmall, media.PreviewMedium, media.PreviewLarge} {
		if expected[size] > 0 {
			// Photos with many details have them in every size, and most have no large preview.
			otherwise = blend(photos[size], stored[size]/expected[size], otherwise)
		}
		scale[size] = otherwise
	}
	return photos, nil
}

// readSpeed says how many times as long as in the table the last photos took that were
// read. Pauses do not count, and neither do photos that failed. The jobs of previews
// alone are deleted after a week, those of the reading stay.
func readSpeed(ctx context.Context, transaction pgx.Tx, searchFaces bool) (slower float64, err error) {
	var photos, large, largeJXL int
	var worked, together float64
	err = transaction.QueryRow(ctx, `
		WITH newest AS (
			SELECT newest.* FROM carlina.libraries AS library
			CROSS JOIN LATERAL (
				SELECT revision_id, inspection_job_id, created_at FROM carlina.asset_revisions
				WHERE library_id = library.library_id AND state = 'ready' AND inspection_job_id IS NOT NULL
				ORDER BY created_at DESC, revision_id LIMIT $1
			) AS newest
			ORDER BY newest.created_at DESC LIMIT $1
		), made AS (
			SELECT attempt.started_at, attempt.finished_at, large.format AS large
			FROM newest
			JOIN carlina.job_attempts AS attempt ON attempt.job_id = newest.inspection_job_id AND attempt.status = 'succeeded'
			LEFT JOIN carlina.previews AS large ON large.revision_id = newest.revision_id AND large.size = 'large'
				AND large.created_at BETWEEN attempt.started_at AND attempt.finished_at
			WHERE attempt.finished_at > attempt.started_at
		)
		SELECT count(*), count(large), count(large) FILTER (WHERE large = 'jxl'),
			COALESCE(EXTRACT(epoch FROM sum(finished_at - started_at)), 0)::float8,
			COALESCE((SELECT EXTRACT(epoch FROM sum(upper(period) - lower(period)))
				FROM (SELECT unnest(range_agg(tstzrange(started_at, finished_at))) AS period FROM made) AS periods), 0)::float8
		FROM made`, enoughPhotos).Scan(&photos, &large, &largeJXL, &together, &worked)
	if err != nil || photos == 0 {
		return 1, err
	}
	usual := (float64(photos)*newSeconds + float64(large)*largeSeconds + float64(largeJXL)*jxlLargeSeconds) / gain(together/worked, searchFaces)
	return blend(photos, worked/usual, 1), nil
}
