package analysis

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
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

type imageGalleryStub struct {
	catalog.GalleryService
	body   []byte
	ticket InputTicket
	closed bool
	opens  int
}

func (s *imageGalleryStub) AuthorizeDerivative(context.Context, string, string, catalog.ByteRange) (catalog.DerivativeAuthorization, error) {
	return catalog.DerivativeAuthorization{MediaType: "image/jpeg", SHA256: s.ticket.SHA256, Bytes: s.ticket.Bytes}, nil
}
func (s *imageGalleryStub) OpenDerivative(context.Context, catalog.DerivativeAuthorization) (catalog.Delivery, error) {
	s.opens++
	return catalog.Delivery{Reader: &closingImageReader{Reader: bytes.NewReader(s.body), closed: &s.closed}, Bytes: s.ticket.Bytes, Length: s.ticket.Bytes}, nil
}

type closingImageReader struct {
	io.Reader
	closed *bool
}

func (r *closingImageReader) Close() error { *r.closed = true; return nil }

func imageFixture(t *testing.T, width, height int) (*inputAuthorityStub, *imageGalleryStub, InputRequest) {
	t.Helper()
	var body bytes.Buffer
	if err := jpeg.Encode(&body, image.NewRGBA(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body.Bytes())
	ticket := InputTicket{UserID: "test-user", DerivativeID: "test-derivative", Recipe: "catalogue", SHA256: hex.EncodeToString(digest[:]), Bytes: int64(body.Len()), Width: width, Height: height}
	return &inputAuthorityStub{ticket: ticket}, &imageGalleryStub{body: body.Bytes(), ticket: ticket}, InputRequest{ItemID: "opaque-item", InputSHA256: ticket.SHA256}
}
func TestReadImageVerifiesExactBytesAndReauthorizes(t *testing.T) {
	authority, gallery, request := imageFixture(t, 32, 24)
	got, err := readImage(t.Context(), authority, gallery, Actor{}, request)
	if err != nil || !bytes.Equal(got.Data, gallery.body) || got.Width != 32 || got.Height != 24 || got.ItemID != request.ItemID || authority.calls != 2 || !gallery.closed {
		t.Fatalf("delivery failed: err=%v calls=%d closed=%t", err, authority.calls, gallery.closed)
	}
}
func TestReadImageRejectsDriftAndClosesReader(t *testing.T) {
	for _, name := range []string{"bytes", "geometry", "recipe-edge", "ticket-drift", "revoked"} {
		t.Run(name, func(t *testing.T) {
			authority, gallery, request := imageFixture(t, 32, 24)
			want := ErrInputNotReady
			switch name {
			case "bytes":
				gallery.body[len(gallery.body)-1] ^= 1
			case "geometry":
				authority.ticket.Width++
			case "recipe-edge":
				authority, gallery, request = imageFixture(t, 769, 1)
			case "ticket-drift":
				authority.after = func(ticket *InputTicket) error { ticket.DerivativeID = "changed"; return nil }
				want = ErrConflict
			case "revoked":
				authority.after = func(*InputTicket) error { return ErrAccessDenied }
				want = ErrAccessDenied
			}
			got, err := readImage(t.Context(), authority, gallery, Actor{}, request)
			if !errors.Is(err, want) || len(got.Data) != 0 || !gallery.closed {
				t.Fatalf("err=%v want=%v bytes=%d closed=%t", err, want, len(got.Data), gallery.closed)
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
	authority, gallery, request := imageFixture(t, 32, 24)
	authority.ticket.Bytes = MaxInputBytes + 1
	if _, err := readImage(t.Context(), authority, gallery, Actor{}, request); !errors.Is(err, ErrInputNotReady) || gallery.opens != 0 {
		t.Fatalf("err=%v opens=%d", err, gallery.opens)
	}
}
