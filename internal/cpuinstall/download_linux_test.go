//go:build linux

package cpuinstall

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBadDownloadsNeverPublish(t *testing.T) {
	for _, kind := range []string{"truncated", "oversized", "hash", "status", "error", "canceled", "length", "redirect-private", "redirect-limit"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			tree, e := f.i.open(true)
			if e != nil {
				t.Fatal(e)
			}
			defer tree.close()
			a := f.i.payload.profile.Wheels[0]
			raw := f.data[a.URL]
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := downloadClient()
			defer client.CloseIdleConnections()
			client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				if kind == "error" {
					return nil, errors.New("private URL diagnostic")
				}
				status := 200
				length := int64(-1)
				body := raw
				switch kind {
				case "truncated":
					body = raw[:len(raw)-1]
				case "oversized":
					body = append(append([]byte(nil), raw...), 'x')
				case "hash":
					body = bytes.Repeat([]byte("x"), len(raw))
				case "status":
					status = 500
				case "canceled":
					cancel()
				case "length":
					length = int64(len(raw) + 1)
				}
				headers := http.Header{}
				if kind == "redirect-private" {
					status = 302
					headers.Set("Location", "http://127.0.0.1/private")
				}
				if kind == "redirect-limit" {
					status = 302
					headers.Set("Location", a.URL)
				}
				return &http.Response{StatusCode: status, ContentLength: length, Body: io.NopCloser(bytes.NewReader(body)), Header: headers}, nil
			})
			e = tree.publish(ctx, a.Target, a.Bytes, a.SHA256, func(w io.Writer) error { return downloadTo(ctx, client, a, w) })
			if e == nil || strings.Contains(e.Error(), "private") {
				t.Fatal("unsafe download outcome")
			}
			if _, e = os.Lstat(filepath.Join(f.i.root, a.Target)); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("bad artifact published")
			}
			temp := filepath.Join(filepath.Dir(filepath.Join(f.i.root, a.Target)), "."+a.Filename+".partial")
			if _, e = os.Lstat(temp); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("failed temp retained")
			}
		})
	}
}
func TestRootAncestorModeAndOwnerAreProtected(t *testing.T) {
	// The test-local open seam deliberately anchors at its private fixture parent.
	// Exercise production ancestor rejection separately without mutating ancestors.
	if _, e := openTree(filepath.Join(os.TempDir(), "cpu-install-must-not-create"), 0, false); e != ErrConflict {
		t.Fatal("world-writable ancestor accepted")
	}
	f := newFixture(t)
	if e := os.Chmod(filepath.Dir(f.i.root), 0777); e != nil {
		t.Fatal(e)
	}
	if _, e := f.i.install(context.Background()); e != ErrConflict {
		t.Fatal("writable fixture ancestor accepted")
	}
	if os.Geteuid() != 0 {
		if _, e := Install(context.Background()); e != ErrPermission {
			t.Fatal(e)
		}
	}
}
