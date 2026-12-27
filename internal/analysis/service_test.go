package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type inputAuthorityStub struct {
	ticket InputTicket
	calls  int
	after  func(*InputTicket) error
}

func (s *inputAuthorityStub) AuthorizeInput(context.Context, Actor, InputRequest) (InputTicket, error) {
	s.calls++
	if s.calls > 1 && s.after != nil {
		if err := s.after(&s.ticket); err != nil {
			return InputTicket{}, err
		}
	}
	return s.ticket, nil
}

type pictureStoreStub struct {
	body   []byte
	err    error
	closed bool
}

func (s *pictureStoreStub) OpenPreviewFile(context.Context, previews.File) (catalog.Delivery, error) {
	return catalog.Delivery{Reader: &closingImageReader{Reader: bytes.NewReader(s.body), closed: &s.closed}}, s.err
}

type closingImageReader struct {
	io.Reader
	closed *bool
}

func (r *closingImageReader) Close() error { *r.closed = true; return nil }

func imageFixture() (*inputAuthorityStub, *pictureStoreStub, InputRequest) {
	body := []byte("a preview")
	digest := sha256.Sum256(body)
	picture := previews.File{ID: "preview", SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(body)), Width: 32, Height: 24}
	return &inputAuthorityStub{ticket: InputTicket{Picture: picture}}, &pictureStoreStub{body: body}, InputRequest{ItemID: "opaque-item", InputSHA256: picture.SHA256}
}
func TestReadImageVerifiesExactBytesAndReauthorizes(t *testing.T) {
	authority, pictures, request := imageFixture()
	got, err := readImage(t.Context(), authority, pictures, Actor{}, request)
	if err != nil || !bytes.Equal(got.Data, pictures.body) || got.Width != 32 || got.Height != 24 || got.ItemID != request.ItemID || authority.calls != 2 || !pictures.closed {
		t.Fatalf("delivery failed: err=%v calls=%d closed=%t", err, authority.calls, pictures.closed)
	}
}
func TestReadImageRejectsWhatHasChanged(t *testing.T) {
	unavailable := errors.New("the disk is gone")
	for name, test := range map[string]struct {
		change func(*inputAuthorityStub, *pictureStoreStub)
		want   error
	}{
		"other bytes":  {func(_ *inputAuthorityStub, pictures *pictureStoreStub) { pictures.body[0] ^= 1 }, nil},
		"more bytes":   {func(_ *inputAuthorityStub, pictures *pictureStoreStub) { pictures.body = append(pictures.body, 1) }, nil},
		"missing file": {func(_ *inputAuthorityStub, pictures *pictureStoreStub) { pictures.err = storage.ErrObjectNotFound }, ErrInputNotReady},
		"unavailable":  {func(_ *inputAuthorityStub, pictures *pictureStoreStub) { pictures.err = unavailable }, unavailable},
		"another picture": {func(authority *inputAuthorityStub, _ *pictureStoreStub) {
			authority.after = func(ticket *InputTicket) error { ticket.Picture.ID = "another"; return nil }
		}, ErrConflict},
		"revoked": {func(authority *inputAuthorityStub, _ *pictureStoreStub) {
			authority.after = func(*InputTicket) error { return ErrAccessDenied }
		}, ErrAccessDenied},
	} {
		t.Run(name, func(t *testing.T) {
			authority, pictures, request := imageFixture()
			test.change(authority, pictures)
			got, err := readImage(t.Context(), authority, pictures, Actor{}, request)
			if err == nil || (test.want != nil && !errors.Is(err, test.want)) || len(got.Data) != 0 || pictures.closed != (pictures.err == nil) {
				t.Fatalf("err=%v want=%v bytes=%d closed=%t", err, test.want, len(got.Data), pictures.closed)
			}
		})
	}
}
func TestInputAdmissionDoesNotStartUnboundedRead(t *testing.T) {
	s := &service{inputSlots: make(chan struct{}, 1)}
	s.inputSlots <- struct{}{}
	if _, err := s.Input(t.Context(), Actor{}, InputRequest{}); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
}
