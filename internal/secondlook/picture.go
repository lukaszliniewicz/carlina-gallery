package secondlook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"

	"golang.org/x/image/draw"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

var (
	// errUnprepared means that a photo has no preview yet, or none that is a picture.
	errUnprepared = errors.New("this photo is not prepared")
	// errNoPicture means that the picture of a photo cannot be read, for whatever reason.
	errNoPicture = errors.New("there is no picture of this photo")
)

// maximumPicture is far more than a small preview has.
const maximumPicture = 4 << 20

// picture returns the small preview of a photo, made smaller. The fewer pixels, the sooner
// the model answers.
func (look *look) picture(ctx context.Context, photo search.Photo) ([]byte, error) {
	previewID := look.pictures[photo.RevisionID]
	if previewID == "" {
		return nil, errUnprepared
	}
	preview, err := look.service.pictures.OpenPreview(ctx, look.looking.UserID, previewID, false)
	if err != nil {
		return nil, err
	}
	contents, err := io.ReadAll(io.LimitReader(preview.Reader, maximumPicture))
	if err = errors.Join(err, preview.Reader.Close()); err != nil {
		return nil, fmt.Errorf("read a small preview: %w", err)
	}
	return smaller(contents)
}

// smaller needs no process of its own like the files of people, because the gallery has
// made this picture itself.
func smaller(contents []byte) ([]byte, error) {
	whole, err := jpeg.Decode(bytes.NewReader(contents))
	if err != nil {
		return nil, errUnprepared
	}
	size := whole.Bounds().Size()
	longer := max(size.X, size.Y)
	if longer <= providers.JudgedSide {
		return contents, nil
	}
	made := image.NewRGBA(image.Rect(0, 0, max(1, size.X*providers.JudgedSide/longer), max(1, size.Y*providers.JudgedSide/longer)))
	draw.CatmullRom.Scale(made, made.Bounds(), whole, whole.Bounds(), draw.Src, nil)
	var picture bytes.Buffer
	if err := jpeg.Encode(&picture, made, &jpeg.Options{Quality: 90}); err != nil {
		return nil, fmt.Errorf("make a picture smaller: %w", err)
	}
	return picture.Bytes(), nil
}
