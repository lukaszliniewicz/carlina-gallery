package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

// PicturesProgram is the name of scripts/pictures.c in the image.
const PicturesProgram = "carlina-pictures"

const (
	// Every one needs up to 90 MB, 0.03 s for a small preview and 0.3 s for a large one.
	conversionsAtOnce = 3
	conversionTime    = 30 * time.Second
	// A preview loses 3 or 4 more points of its SSIMULACRA 2 score with this quality of
	// jpegli. With 95 that would be 2, for files 20% larger.
	convertedJPEG = "preview.jpg[jpegli=90]"
)

// Converter makes JPEGs of previews that are JPEG XL, for browsers, programs and
// models that cannot read those. Nothing is stored: the newest ones stay in memory.
type Converter struct {
	command string
	runner  commandRunner
	slots   *semaphore.Weighted
	running singleflight.Group
	newest  newestJPEGs
}

// NewConverter keeps up to the given number of bytes in memory.
func NewConverter(keep int) *Converter {
	return newConverter(PicturesProgram, keep, execCommandRunner{})
}

func newConverter(command string, keep int, runner commandRunner) *Converter {
	return &Converter{command: command, runner: runner, slots: semaphore.NewWeighted(conversionsAtOnce), newest: newestJPEGs{limit: keep}}
}

// errLeft ends a conversion that has not begun, because nobody waits for it any more
// except those who came later.
var errLeft = errors.New("whoever asked first has left")

// JPEG returns the preview with this ID as a JPEG, which belongs to the caller. If it
// is not known yet, read returns the JPEG XL. Everybody who wants the same preview at
// the same time gets the result of one conversion.
func (converter *Converter) JPEG(ctx context.Context, id string, read func(context.Context) ([]byte, error)) ([]byte, error) {
	if known := converter.newest.get(id); known != nil {
		return known, nil
	}
	converted, err, _ := converter.running.Do(id, func() (any, error) {
		if known := converter.newest.get(id); known != nil {
			return known, nil
		}
		// Whoever leaves while others are served does not get a conversion.
		if err := converter.slots.Acquire(ctx, 1); err != nil {
			return nil, errLeft
		}
		defer converter.slots.Release(1)
		// Others may wait for this, so it goes on when the first one leaves.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), conversionTime)
		defer cancel()
		contents, err := read(ctx)
		if err != nil {
			return nil, err
		}
		if contents, err = converter.convert(ctx, contents, convertedJPEG); err != nil {
			return nil, err
		}
		converter.newest.add(id, contents)
		return contents, nil
	})
	if errors.Is(err, errLeft) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return converter.JPEG(ctx, id, read) // Somebody else has left.
	}
	if err != nil {
		return nil, err
	}
	return slices.Clone(converted.([]byte)), nil
}

// convert writes a JPEG XL as another file, whose name can have options for
// scripts/pictures.c.
func (converter *Converter) convert(ctx context.Context, contents []byte, wanted string) ([]byte, error) {
	directory, err := privateFolder("", "convert")
	if err != nil {
		return nil, previewStorageFailure()
	}
	defer os.RemoveAll(directory)
	input, output := filepath.Join(directory, "preview.jxl"), filepath.Join(directory, wanted)
	if err := writePrivateFile(input, contents); err != nil {
		return nil, previewStorageFailure()
	}
	if message, err := converter.runner.Run(ctx, converter.command, "", input, output, "0"); err != nil {
		return nil, classifyRenderCommandFailure(ctx, err, message)
	}
	path, _, _ := strings.Cut(output, "[")
	converted, err := os.ReadFile(path)
	if err != nil {
		return nil, previewStorageFailure()
	}
	return converted, nil
}

// newestJPEGs holds pictures up to a number of bytes and forgets the oldest first.
type newestJPEGs struct {
	mutex        sync.Mutex
	limit, bytes int
	pictures     map[string][]byte
	order        []string
}

func (newest *newestJPEGs) get(id string) []byte {
	newest.mutex.Lock()
	defer newest.mutex.Unlock()
	return slices.Clone(newest.pictures[id])
}

func (newest *newestJPEGs) add(id string, contents []byte) {
	newest.mutex.Lock()
	defer newest.mutex.Unlock()
	if len(contents) > newest.limit {
		return
	}
	if newest.pictures == nil {
		newest.pictures = map[string][]byte{}
	}
	newest.pictures[id] = contents
	newest.order = append(newest.order, id)
	for newest.bytes += len(contents); newest.bytes > newest.limit; newest.order = newest.order[1:] {
		oldest := newest.order[0]
		newest.bytes -= len(newest.pictures[oldest])
		delete(newest.pictures, oldest)
	}
}
