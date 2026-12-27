package catalog

import (
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
)

const (
	effectiveCaptureDateSelectorVersion = capturedate.EffectiveSelectorVersion
	effectiveCaptureDateSelectorSQL     = capturedate.EffectiveSelectorSQL
)

// captureDate has the columns of the selector, without captured_at. All are NULL
// for a photo without a date.
type captureDate struct {
	local             pgtype.Timestamp
	source, precision pgtype.Text
	offset            pgtype.Int2
}

func (date captureDate) addTo(item *TimelineItem) {
	if !date.local.Valid {
		return
	}
	item.CapturedLocal = date.local.Time.Format("2006-01-02T15:04:05.999999999")
	item.CaptureProvenance, item.CapturePrecision = date.source.String, date.precision.String
	if date.offset.Valid {
		item.CaptureOffsetMinutes = &date.offset.Int16
	}
}
