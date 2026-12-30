package media

import (
	"context"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
)

const (
	// Somebody has already said that there is a face, so a mark needs a lower score than
	// a find of the gallery. Many faces in profile only reach this one.
	markedFaceScore = 0.3
	// markedFaceEdge is the longer side of the part of a photo in which the job looks for
	// the points of a marked face. The face fills much of it, as a large one does in the
	// smaller picture of a normal search.
	markedFaceEdge = faceSearchEdge / 2
)

// MarkedFace is a face that somebody has marked by hand, with what the job made of it.
type MarkedFace struct {
	Face Face
	// Found says that the detector has found the points of the face. Without them, there is
	// a cut-out, but nothing that could be compared with other faces.
	Found bool
}

// RefineMarked makes the cut-out of a face that somebody has marked in a photo. If
// lookForPoints is true, it also looks for the points of the face.
func (renderer *Renderer) RefineMarked(
	ctx context.Context, source Original, area Box, lookForPoints bool, use func(MarkedFace) error,
) error {
	directory, input, err := renderer.prepare(ctx, source)
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	decoded := source.decoded
	if decoded == nil {
		decoded = decodeInto(directory)
		if err := renderer.run(ctx, renderer.options.PicturesCommand, decoded.arguments(profilePath(directory), input)...); err != nil {
			return err
		}
	}
	photo := pixels{decoded.stored, source.Width, source.Height}
	width, height := float64(photo.width), float64(photo.height)
	// The frame is like a find without points.
	place := candidate{area.X * width, area.Y * height, area.Width * width, area.Height * height}
	marked := MarkedFace{}
	if lookForPoints {
		best, found, err := renderer.findMarked(ctx, directory, photo, area, place)
		if err != nil {
			return err
		}
		if found {
			place, marked.Found = best, true
		}
	}
	face, around := describeFace(place, photo.width, photo.height)
	if around.Empty() {
		return outsideThePhoto()
	}
	face.Pixels = int(math.Round(place.longerSide()))
	face.Path = filepath.Join(directory, "marked.jpg")
	marked.Face = face
	arguments := append([]string{profilePath(directory)}, cut(photo.path, face.Path, around, place.longerSide())...)
	if err := renderer.run(ctx, renderer.options.PicturesCommand, arguments...); err != nil {
		return err
	}
	return use(marked)
}

// findMarked looks for a face in the part of a photo around a frame, with all the
// pixels that the photo has there. Of several, it takes the one that fits the frame best.
func (renderer *Renderer) findMarked(
	ctx context.Context, directory string, photo pixels, area Box, frame candidate,
) (best candidate, found bool, err error) {
	_, around := describeFace(frame, photo.width, photo.height)
	if around.Empty() {
		return best, false, outsideThePhoto()
	}
	path := filepath.Join(directory, "around.v")
	if err := renderer.run(ctx, renderer.options.PicturesCommand, profilePath(directory), photo.path, path,
		pictureOf(around, markedFaceEdge)); err != nil {
		return best, false, err
	}
	picture, err := readRGB(path)
	if err != nil {
		return best, false, err
	}
	finds, err := renderer.markedDetector.find(ctx, []rgb{picture})
	if err != nil {
		return best, false, err
	}
	var overlap float64
	for _, place := range finds[0] {
		if !place.valid() {
			return best, false, renderFailure("media.faces_failed", "the search for faces failed", true)
		}
		place = place.scaled(float64(around.Dx()) / float64(picture.width)).moved(around.Min)
		face, _ := describeFace(place, photo.width, photo.height)
		if !MarkMatches(area, face.Box) {
			continue
		}
		if shared := Overlap(area, face.Box); !found || shared > overlap || shared == overlap && place.score() > best.score() {
			best, found, overlap = place, true, shared
		}
	}
	return best, found, nil
}

func outsideThePhoto() error {
	return renderFailure("media.face_picture", "the marked face is outside the photo", false)
}

// pictureOf is how scripts/pictures.c is told which part of a photo a picture shows, and
// how long its longer side may be.
func pictureOf(area image.Rectangle, longest int) string {
	return fmt.Sprintf("%d,%d,%d,%d,%d", longest, area.Min.X, area.Min.Y, area.Dx(), area.Dy())
}
