package media

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// conversions takes the place of the program for pictures: its JPEGs are the contents
// of the JPEG XL in capital letters.
type conversions struct {
	count, atOnce, most atomic.Int32
	time                time.Duration
}

func (conversions *conversions) Run(ctx context.Context, _ string, arguments ...string) ([]byte, error) {
	conversions.count.Add(1)
	if now := conversions.atOnce.Add(1); now > conversions.most.Load() {
		conversions.most.Store(now)
	}
	defer conversions.atOnce.Add(-1)
	select {
	case <-time.After(conversions.time):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	contents, err := os.ReadFile(arguments[1])
	if err != nil || string(contents) == "damaged" {
		return []byte("cannot read " + arguments[1]), errors.New("exit status 1")
	}
	path, _, _ := strings.Cut(arguments[2], "[")
	return nil, os.WriteFile(path, []byte(strings.ToUpper(string(contents))), 0o600)
}

func reading(contents string) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return []byte(contents), nil }
}

func TestConverterKeepsTheNewest(t *testing.T) {
	t.Parallel()
	program := &conversions{}
	converter := newConverter("test-pictures", 10, program)
	for _, wanted := range []struct {
		id, contents string
		conversions  int32
	}{
		{"a", "aaaa", 1},
		{"b", "bbbb", 2},
		{"a", "aaaa", 2},
		{"c", "cccc", 3}, // The first one has to go.
		{"b", "bbbb", 3},
		{"a", "aaaa", 4},
		{"large", "larger than all", 5},
		{"large", "larger than all", 6},
		{"a", "aaaa", 6},
	} {
		got, err := converter.JPEG(t.Context(), wanted.id, reading(wanted.contents))
		if err != nil || string(got) != strings.ToUpper(wanted.contents) || program.count.Load() != wanted.conversions {
			t.Errorf("%s = %q, %v after %d conversions, want %d", wanted.id, got, err, program.count.Load(), wanted.conversions)
		}
		clear(got) // It belongs to the caller.
	}
}

func TestConverterSharesTheWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		program := &conversions{time: time.Second}
		converter := newConverter("test-pictures", 0, program)
		var all sync.WaitGroup
		ask := func(ctx context.Context, id string, want error) {
			all.Go(func() {
				got, err := converter.JPEG(ctx, id, reading(id))
				if !errors.Is(err, want) || err == nil && string(got) != strings.ToUpper(id) {
					t.Errorf("%s = %q, %v, want %v", id, got, err, want)
				}
			})
			synctest.Wait()
		}
		first, leave := context.WithCancel(t.Context())
		ask(first, "same", nil)
		ask(t.Context(), "same", nil)
		leave() // The other one still gets the picture.
		for _, id := range []string{"b", "c", "d", "e"} {
			ask(t.Context(), id, nil)
		}
		impatient, cancel := context.WithTimeout(t.Context(), time.Second/2)
		defer cancel()
		ask(impatient, "f", context.DeadlineExceeded)
		all.Wait()
		if program.count.Load() != 5 || program.most.Load() > conversionsAtOnce {
			t.Errorf("%d conversions, %d at once", program.count.Load(), program.most.Load())
		}
	})
}

// Everybody who waits for one picture takes one place, so that others get theirs.
func TestConverterHasOnePlaceForEachPicture(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		program := &conversions{time: time.Second}
		converter := newConverter("test-pictures", 0, program)
		begun := time.Now()
		var all sync.WaitGroup
		for _, id := range []string{"same", "same", "same", "b", "c"} {
			all.Go(func() {
				if _, err := converter.JPEG(t.Context(), id, reading(id)); err != nil {
					t.Error(err)
				}
			})
			synctest.Wait()
		}
		all.Wait()
		if took := time.Since(begun); took != time.Second || program.count.Load() != 3 {
			t.Errorf("%d conversions took %s", program.count.Load(), took)
		}
	})
}

// Whoever waits for a picture that somebody else has asked for can leave, also while that
// one still waits for a place.
func TestConverterLetsThoseGoWhoWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		converter := newConverter("test-pictures", 0, &conversions{time: time.Second})
		var all sync.WaitGroup
		for _, id := range []string{"a", "b", "c", "same"} {
			all.Go(func() {
				if _, err := converter.JPEG(t.Context(), id, reading(id)); err != nil {
					t.Errorf("%s: %v", id, err)
				}
			})
			synctest.Wait()
		}
		begun := time.Now()
		impatient, cancel := context.WithTimeout(t.Context(), time.Second/2)
		defer cancel()
		_, err := converter.JPEG(impatient, "same", reading("same"))
		if took := time.Since(begun); !errors.Is(err, context.DeadlineExceeded) || took != time.Second/2 {
			t.Errorf("they leave after %s: %v", took, err)
		}
		all.Wait()
	})
}

// If the first one leaves before a conversion has begun, the others still get it.
func TestConverterGoesOnForThoseWhoStay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		program := &conversions{time: time.Second}
		converter := newConverter("test-pictures", 0, program)
		var all sync.WaitGroup
		ask := func(ctx context.Context, id string, want error) {
			all.Go(func() {
				if _, err := converter.JPEG(ctx, id, reading(id)); !errors.Is(err, want) {
					t.Errorf("%s: %v, want %v", id, err, want)
				}
			})
			synctest.Wait()
		}
		for _, id := range []string{"a", "b", "c"} {
			ask(t.Context(), id, nil)
		}
		first, leave := context.WithCancel(t.Context())
		ask(first, "same", context.Canceled)
		ask(t.Context(), "same", nil)
		ask(t.Context(), "same", nil)
		leave()
		all.Wait()
		if program.count.Load() != 4 {
			t.Errorf("%d conversions, want 4", program.count.Load())
		}
	})
}

func TestConverterReportsFailures(t *testing.T) {
	t.Parallel()
	program := &conversions{}
	converter := newConverter("test-pictures", 100, program)
	gone := errors.New("the file is gone")
	if _, err := converter.JPEG(t.Context(), "a", func(context.Context) ([]byte, error) { return nil, gone }); !errors.Is(err, gone) {
		t.Errorf("error = %v, want that of the reader", err)
	}
	_, err := converter.JPEG(t.Context(), "a", reading("damaged"))
	if code, _, _ := ClassifyRenderError(err); code != "media.preview_encode" || strings.Contains(Cause(err), "carlina-convert") {
		t.Errorf("error = %v, cause %q", err, Cause(err))
	}
	if got, err := converter.JPEG(t.Context(), "a", reading("whole")); err != nil || string(got) != "WHOLE" {
		t.Errorf("after a failure: %q, %v", got, err)
	}
}
