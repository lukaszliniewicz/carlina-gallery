//go:build integration

package previews

import (
	"math"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestWhatTheChoicesMeanForAGallery(t *testing.T) {
	f := newFixture(t)
	var choices Choices
	read := func(atOnce int) {
		t.Helper()
		var err error
		if choices, err = f.previews.Choices(t.Context(), atOnce, false, false); err != nil {
			t.Fatal(err)
		}
	}
	choice := func(format media.PreviewFormat, quality media.PreviewQuality, inAdvance bool) (found Choice) {
		t.Helper()
		for _, one := range choices.Choices {
			if one.Format == format && one.Quality == quality && one.LargeInAdvance == inAdvance {
				return one
			}
		}
		t.Fatalf("no choice of %s, %s, %t", format, quality, inAdvance)
		return Choice{}
	}
	about := func(what string, got int64, want float64) {
		t.Helper()
		if math.Abs(float64(got)-want) > 1+want/1000 {
			t.Errorf("%s = %d, want %.0f", what, got, want)
		}
	}

	read(1)
	if choices.Photos != 0 || choices.Ready != 0 || choices.Measured || len(choices.Choices) != 12 {
		t.Fatalf("an empty gallery: %+v", choices)
	}
	jpeg, large := choice(media.PreviewJPEG, media.QualityBalanced, false), choice(media.PreviewJPEG, media.QualityBalanced, true)
	about("the wait for a large preview", int64(jpeg.OpensMS), 1000*(607e3/2.5e6+screenSeconds))
	about("the first wait", int64(jpeg.FirstOpensMS-jpeg.OpensMS), 1000*(againSeconds+largeSeconds))
	if large.FirstOpensMS != large.OpensMS || jpeg.Bytes != 0 || jpeg.Seconds != 0 {
		t.Errorf("choices without photos: %+v, %+v", jpeg, large)
	}

	// The next ones are found, but have not been read. The first of them is here already.
	f.AddFolderPhoto(t, f.original())
	unread := f.photo(t)
	f.exec(t, `UPDATE carlina.asset_revisions SET state = 'pending_metadata' WHERE revision_id = $1`, unread.RevisionID)
	f.exec(t, `UPDATE carlina.jobs SET state = 'queued', finished_at = NULL
		WHERE job_id = (SELECT inspection_job_id FROM carlina.asset_revisions WHERE revision_id = $1)`, unread.RevisionID)
	f.exec(t, `UPDATE carlina.source_bindings SET waiting = 99`)
	f.SetTrashed(t, f.photo(t).AssetID, true)
	read(4)
	jpeg, large = choice(media.PreviewJPEG, media.QualityBalanced, false), choice(media.PreviewJXL, media.QualityFine, true)
	if choices.Photos != 100 || choices.Ready != 0 {
		t.Errorf("photos that wait: %+v", choices)
	}
	about("two sizes", jpeg.Bytes, 100*138e3)
	about("three sizes as JPEG XL", large.Bytes, 100*872e3)
	about("the space that three sizes still need", large.MoreBytes, 100*872e3)
	about("the time for two sizes", jpeg.Seconds, 100*newSeconds/gain(4, false))
	about("the time for three sizes as JPEG XL", large.Seconds, 100*(newSeconds+largeSeconds+jxlSeconds+jxlLargeSeconds)/gain(4, false))

	f.SetTrashed(t, unread.AssetID, true)

	// Then most are there. They take half of what the table says, and twice the time.
	f.exec(t, `UPDATE carlina.source_bindings SET waiting = 0`)
	var photos []testsupport.Photo
	for range enoughPhotos {
		photo := f.photo(t)
		photos = append(photos, photo)
		f.AddPreview(t, photo, "small")
		f.AddPreview(t, photo, "medium")
	}
	f.exec(t, `UPDATE carlina.previews SET byte_length = CASE size WHEN 'small' THEN 23500 ELSE 45500 END`)
	read(1)
	small := blend(enoughPhotos, 0.5, 1)
	medium := blend(enoughPhotos, 0.5, small)
	about("two sizes of photos with few details", choice(media.PreviewJPEG, media.QualityBalanced, false).Bytes, (enoughPhotos+1)*(47e3*small+91e3*medium))
	// Large ones that somebody has opened stay, and only a choice with large ones replaces them.
	f.AddPreview(t, photos[0], "large")
	f.exec(t, `UPDATE carlina.previews SET byte_length = 5000000 WHERE size = 'large'`)
	read(1)
	for _, inAdvance := range []bool{false, true} {
		same, there := choice(media.PreviewJPEG, media.QualityBalanced, inAdvance), enoughPhotos*69e3
		if inAdvance {
			there += 5e6
		}
		about("the space that is still needed", same.MoreBytes, float64(same.Bytes)-there)
	}
	// Those that are there are made again in any case.
	two, three := choice(media.PreviewJPEG, media.QualityBalanced, false), choice(media.PreviewJPEG, media.QualityBalanced, true)
	about("the space for making all again", two.AgainBytes, float64(two.Bytes)+float64(three.Bytes-two.Bytes)/float64(choices.Photos))
	about("the same with large ones in advance", three.AgainBytes, float64(three.Bytes))
	if smaller := choice(media.PreviewJXL, media.QualityCompact, false); smaller.MoreBytes != 0 {
		t.Errorf("smaller previews need %d more bytes", smaller.MoreBytes)
	}
	f.exec(t, `DELETE FROM carlina.previews WHERE size = 'large'`)
	if !choices.Measured || choices.Ready != enoughPhotos || choices.Photos != enoughPhotos+1 {
		t.Errorf("%d of %d photos are ready, measured %t", choices.Ready, choices.Photos, choices.Measured)
	}

	attempts := func(atOnce int) {
		t.Helper()
		// There was an hour without photos in between, and a photo that failed.
		f.exec(t, `DELETE FROM carlina.job_attempts`)
		f.exec(t, `
			INSERT INTO carlina.job_attempts (job_id, attempt_number, worker_id, lease_token, status, started_at, finished_at)
			SELECT inspection_job_id, 1, 'test', gen_random_uuid(), 'succeeded', start, start + $2::float8 * interval '1 second'
			FROM (
				SELECT inspection_job_id, timestamptz '2026-01-01Z' + ((row_number() OVER () - 1) / $1::int) * $2::float8 * interval '1 second'
					+ CASE WHEN row_number() OVER () > 150 THEN interval '1 hour' ELSE interval '0' END AS start
				FROM carlina.previews JOIN carlina.asset_revisions USING (revision_id) WHERE size = 'medium'
			) AS photo`, atOnce, 2*newSeconds)
		f.exec(t, `
			INSERT INTO carlina.job_attempts (job_id, attempt_number, worker_id, lease_token, status, started_at, finished_at)
			SELECT job_id, 2, 'test', gen_random_uuid(), 'retryable', '2026-01-02Z', '2026-01-03Z' FROM carlina.job_attempts LIMIT 1`)
	}
	attempts(1)
	read(1)
	slower := blend(enoughPhotos, 2, 1)
	about("the time on a slow computer", choice(media.PreviewJPEG, media.QualityBalanced, false).Seconds, slower*(newSeconds+enoughPhotos*againSeconds))
	jpeg = choice(media.PreviewJPEG, media.QualityBalanced, false)
	about("the first wait there", int64(jpeg.FirstOpensMS-jpeg.OpensMS), 1000*slower*(againSeconds+largeSeconds))
	// With two at a time, one takes longer than alone.
	attempts(2)
	read(1)
	slower = blend(enoughPhotos, gain(2, false), 1)
	about("the time after two at a time", choice(media.PreviewJPEG, media.QualityBalanced, false).Seconds, slower*(newSeconds+enoughPhotos*againSeconds))
	// These had their large previews made too, so the computer is not that slow.
	for _, photo := range photos {
		f.AddPreview(t, photo, "large")
	}
	f.exec(t, `
		UPDATE carlina.previews AS preview SET byte_length = 1214000, format = 'jxl', created_at = attempt.finished_at
		FROM carlina.asset_revisions AS revision JOIN carlina.job_attempts AS attempt ON attempt.job_id = revision.inspection_job_id AND attempt.status = 'succeeded'
		WHERE preview.size = 'large' AND revision.revision_id = preview.revision_id`)
	read(1)
	slower = blend(enoughPhotos, gain(2, false)*newSeconds/(newSeconds+largeSeconds+jxlLargeSeconds), 1)
	jpeg = choice(media.PreviewJPEG, media.QualityBalanced, false)
	about("the time after large ones", jpeg.Seconds, slower*(newSeconds+enoughPhotos*againSeconds))
	about("the wait for large ones with many details", int64(choice(media.PreviewJXL, media.QualityBalanced, true).OpensMS),
		1000*(506e3*blend(enoughPhotos, 1214.0/506, medium)/2.5e6+screenSeconds))
}
