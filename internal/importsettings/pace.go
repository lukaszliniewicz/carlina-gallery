package importsettings

import (
	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

// Pace says how much of the computer the gallery takes to read photos.
type Pace string

const (
	// PaceFull reads a photo for each processor, as far as the memory goes.
	PaceFull Pace = "full"
	// PaceBackground leaves most of the computer to others.
	PaceBackground Pace = "background"
)

// usualPhotoBytes is what a photo of 24 megapixels reserves.
var usualPhotoBytes = media.PhotoMemory(imageformat.FormatJPEG, 6000, 4000, true)

// Memory is what the photos that are read at the same time may take together.
type Memory struct {
	Shared int64
	// Waited is for photos that somebody waits for in front of a screen, on top of
	// what is free of the rest.
	Waited int64
}

// MemoryOn leaves half of a computer to the database and to everything else.
func MemoryOn(here computer.Computer) Memory {
	all := max(here.MemoryBytes/2, 1<<30)
	waited := max(all/4, usualPhotoBytes)
	return Memory{Shared: all - waited, Waited: waited}
}

// ModelThreads is how many processors the model for search by meaning uses while it
// looks at photos. More than four make it hardly any faster.
func (pace Pace) ModelThreads(here computer.Computer) int {
	if pace == PaceBackground {
		return 1
	}
	return max(min(here.Processors/2, 4), 1)
}

// AtOnce is how many photos are read at a time. A photo that somebody waits for
// comes on top.
func (pace Pace) AtOnce(here computer.Computer) int {
	photos := min(here.Processors, int(MemoryOn(here).Shared/usualPhotoBytes))
	if pace == PaceBackground {
		photos = min(photos, here.Processors/4)
	}
	return max(photos, 1)
}
