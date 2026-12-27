package analysis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type imageAuthorizer interface {
	AuthorizeInput(context.Context, Actor, InputRequest) (InputTicket, error)
}

// pictureStore opens the file of a preview. A file that is gone is
// storage.ErrObjectNotFound, and the preview is then made again.
type pictureStore interface {
	OpenPreviewFile(context.Context, previews.File) (catalog.Delivery, error)
}

type service struct {
	*Repository
	pictures   pictureStore
	inputSlots chan struct{}
}

// NewService lets an analysis read previews. Image bytes never pass through a
// model/provider implementation in Gallery.
func NewService(repository *Repository, pictures pictureStore) (Service, error) {
	if repository == nil || pictures == nil {
		return nil, ErrInvalidInput
	}
	return &service{Repository: repository, pictures: pictures, inputSlots: make(chan struct{}, 4)}, nil
}

func (s *service) Input(ctx context.Context, actor Actor, input InputRequest) (Image, error) {
	select {
	case s.inputSlots <- struct{}{}:
		defer func() { <-s.inputSlots }()
	default:
		return Image{}, ErrLimit
	}
	return readImage(ctx, s.Repository, s.pictures, actor, input)
}

// readImage returns the picture that a claim was given, if it is still the same
// after it has been read. It returns ErrInputNotReady when the picture has to be
// made again; the claim is then best released.
func readImage(ctx context.Context, authority imageAuthorizer, pictures pictureStore, actor Actor, input InputRequest) (Image, error) {
	ticket, err := authority.AuthorizeInput(ctx, actor, input)
	if err != nil {
		return Image{}, err
	}
	picture := ticket.Picture
	delivery, err := pictures.OpenPreviewFile(ctx, picture)
	if errors.Is(err, storage.ErrObjectNotFound) {
		return Image{}, ErrInputNotReady
	}
	if err != nil {
		return Image{}, fmt.Errorf("open the picture for an analysis: %w", err)
	}
	defer delivery.Reader.Close() //nolint:errcheck
	body, err := io.ReadAll(io.LimitReader(delivery.Reader, picture.Bytes+1))
	if err != nil {
		return Image{}, fmt.Errorf("read the picture for an analysis: %w", err)
	}
	if digest := sha256.Sum256(body); hex.EncodeToString(digest[:]) != picture.SHA256 {
		return Image{}, errors.New("the picture for an analysis is damaged")
	}
	current, err := authority.AuthorizeInput(ctx, actor, input)
	if err != nil {
		return Image{}, err
	}
	if current != ticket {
		return Image{}, ErrConflict
	}
	return Image{ItemID: input.ItemID, SHA256: picture.SHA256, Width: picture.Width, Height: picture.Height, Data: body}, nil
}
