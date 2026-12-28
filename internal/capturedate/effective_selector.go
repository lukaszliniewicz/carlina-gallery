package capturedate

// EffectiveSelectorVersion changes with the meaning of a date. It is part of the
// cursors that depend on it.
const EffectiveSelectorVersion = "capture-effective-v4"

// EffectiveSelectorSQL joins the date of a photo, as the list of photos has it.
// The surrounding query provides `asset`. captured_at is the same clock written
// as UTC, because the borders of a filter arrive that way too.
const EffectiveSelectorSQL = `
	LEFT JOIN LATERAL (
		SELECT photo.taken_at AT TIME ZONE 'UTC' AS captured_at, photo.taken_at AS captured_local,
			CASE photo.taken_from WHEN 'day in name' THEN 'name' WHEN 'corrected day' THEN 'correction' ELSE photo.taken_from END AS capture_provenance,
			CASE WHEN photo.taken_from IN ('day in name', 'corrected day') THEN 'day' ELSE 'second' END AS precision,
			photo.taken_offset AS offset_minutes
		FROM carlina.listed_photos AS photo
		WHERE photo.asset_id = asset.asset_id AND photo.taken_from <> 'import'
	) AS capture_effective ON TRUE
`
