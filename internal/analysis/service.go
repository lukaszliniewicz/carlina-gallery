package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image/jpeg"
	"io"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
)

type imageAuthorizer interface {
	AuthorizeInput(context.Context, Actor, InputRequest) (InputTicket, error)
}

type service struct {
	*Repository
	gallery    catalog.GalleryService
	inputSlots chan struct{}
}

// NewService shares catalog delivery and its current source/store authority.
// Image bytes never pass through a model/provider implementation in Gallery.
func NewService(repository *Repository, gallery catalog.GalleryService) (Service, error) {
	if repository == nil || gallery == nil {
		return nil, ErrInvalidInput
	}
	return &service{Repository: repository, gallery: gallery, inputSlots: make(chan struct{}, 4)}, nil
}

func (s *service) Input(ctx context.Context, actor Actor, input InputRequest) (Image, error) {
	select {
	case s.inputSlots <- struct{}{}:
		defer func() { <-s.inputSlots }()
	default:
		return Image{}, ErrLimit
	}
	return readImage(ctx, s.Repository, s.gallery, actor, input)
}

func readImage(ctx context.Context, authority imageAuthorizer, gallery catalog.GalleryService, actor Actor, input InputRequest) (Image, error) {
	ticket, err := authority.AuthorizeInput(ctx, actor, input)
	if err != nil {
		return Image{}, err
	}
	maximumEdge := 0
	switch ticket.Recipe {
	case "catalogue":
		maximumEdge = 768
	case "screen":
		maximumEdge = 2560
	}
	if maximumEdge == 0 || ticket.Width < 1 || ticket.Height < 1 || ticket.Bytes < 1 || ticket.Bytes > MaxInputBytes || ticket.SHA256 != input.InputSHA256 || !ValidDigest(ticket.SHA256) {
		return Image{}, ErrInputNotReady
	}
	authorized, err := gallery.AuthorizeDerivative(ctx, ticket.UserID, ticket.DerivativeID, catalog.ByteRange{})
	if err != nil {
		return Image{}, ErrInputNotReady
	}
	if authorized.MediaType != "image/jpeg" || authorized.SHA256 != ticket.SHA256 || authorized.Bytes != ticket.Bytes {
		return Image{}, ErrInputNotReady
	}
	delivery, err := gallery.OpenDerivative(ctx, authorized)
	if err != nil {
		return Image{}, ErrInputNotReady
	}
	if delivery.Reader == nil {
		return Image{}, ErrInputNotReady
	}
	defer delivery.Reader.Close() //nolint:errcheck
	ok := false
	var body []byte
	defer func() { delivery.FinalizeDerivativeCache(ok, int64(len(body))) }()
	body, err = io.ReadAll(io.LimitReader(delivery.DerivativeReader(), MaxInputBytes+1))
	if err != nil || int64(len(body)) != ticket.Bytes || int64(len(body)) > MaxInputBytes {
		return Image{}, ErrInputNotReady
	}
	digest := sha256.Sum256(body)
	if hex.EncodeToString(digest[:]) != ticket.SHA256 {
		return Image{}, ErrInputNotReady
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(body))
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > maximumEdge || config.Height > maximumEdge {
		return Image{}, ErrInputNotReady
	}
	if ticket.Width != config.Width || ticket.Height != config.Height {
		return Image{}, ErrInputNotReady
	}
	current, err := authority.AuthorizeInput(ctx, actor, input)
	if err != nil {
		return Image{}, err
	}
	if current != ticket {
		return Image{}, ErrConflict
	}
	ok = true
	return Image{ItemID: input.ItemID, SHA256: ticket.SHA256, Width: config.Width, Height: config.Height, Data: body}, nil
}
