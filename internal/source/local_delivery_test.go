package source

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSpoolVerifiedLocalOriginalUnlinksOnlyAfterPinnedClose(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	coordinator := &Coordinator{localOriginalSpoolDirectory: directory}
	spooled, err := coordinator.spoolVerifiedLocalOriginal(context.Background(),
		io.NopCloser(strings.NewReader("exact bytes")), int64(len("exact bytes")), "")
	if err != nil {
		t.Fatal(err)
	}
	defer spooled.Close()
	content, err := io.ReadAll(spooled)
	if err != nil || string(content) != "exact bytes" {
		t.Fatalf("read verified spool = %q, %v", content, err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("verified spool left a visible file: entries=%v error=%v", entries, err)
	}

	_, err = coordinator.spoolVerifiedLocalOriginal(context.Background(),
		&closeErrorBody{ReadCloser: io.NopCloser(strings.NewReader("exact bytes")), closeErr: ErrChanged},
		int64(len("exact bytes")), "")
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("spool changed descriptor error = %v, want ErrChanged", err)
	}
	entries, err = os.ReadDir(directory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("rejected spool left a visible file: entries=%v error=%v", entries, err)
	}
}

func TestSpoolVerifiedLocalOriginalRejectsMalformedOpaqueTag(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	coordinator := &Coordinator{localOriginalSpoolDirectory: directory}
	_, err := coordinator.spoolVerifiedLocalOriginal(context.Background(),
		io.NopCloser(strings.NewReader("same length")), int64(len("same length")),
		`"local-v1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"`)
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("spool malformed opaque tag = %v, want ErrChanged", err)
	}
	entries, readErr := os.ReadDir(directory)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("rejected digest spool left a visible file: entries=%v error=%v", entries, readErr)
	}
}

func TestLocalOriginalSpoolGovernorBoundsCapacityAndReleasesOnce(t *testing.T) {
	t.Parallel()
	governor := newLocalOriginalSpoolGovernor(2)
	firstRelease, err := governor.reserve(context.Background(), 8, 10)
	if err != nil {
		t.Fatal(err)
	}
	blockedContext, cancelBlocked := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelBlocked()
	blocked := make(chan error, 1)
	go func() {
		_, err := governor.reserve(blockedContext, 3, 10)
		blocked <- err
	}()
	if err := <-blocked; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reserve beyond aggregate spool budget = %v, want deadline exceeded", err)
	}

	// The byte reservation is now released once, even if the HTTP stack closes
	// its body twice. A maximum-sized reservation must become immediately
	// available rather than leaking capacity after the first response.
	file, err := os.CreateTemp(t.TempDir(), "spool")
	if err != nil {
		t.Fatal(err)
	}
	spool := &localOriginalSpool{File: file, release: firstRelease}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := spool.Close(); err != nil {
		t.Fatalf("second spool close = %v", err)
	}
	maximumRelease, err := governor.reserve(context.Background(), 10, 10)
	if err != nil {
		t.Fatalf("reserve after release = %v", err)
	}
	maximumRelease()

	concurrency := newLocalOriginalSpoolGovernor(1)
	release, err := concurrency.reserve(context.Background(), 5, 20)
	if err != nil {
		t.Fatal(err)
	}
	timeout, cancelTimeout := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelTimeout()
	if _, err := concurrency.reserve(timeout, 5, 20); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reserve beyond concurrent spool capacity = %v, want deadline exceeded", err)
	}
	release()
}

func TestSpoolVerifiedLocalOriginalHonorsCancellationAndCleansUp(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	coordinator := &Coordinator{localOriginalSpoolDirectory: directory}
	spoolContext, cancel := context.WithCancel(context.Background())
	_, err := coordinator.spoolVerifiedLocalOriginal(spoolContext,
		&cancelAfterFirstReadBody{cancel: cancel, content: []byte("exact bytes")}, int64(len("exact bytes")), "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("spool after cancellation = %v, want context.Canceled", err)
	}
	entries, readErr := os.ReadDir(directory)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("cancelled spool left a visible file: entries=%v error=%v", entries, readErr)
	}
}

func TestCopyVerifiedLocalSpoolNeverStagesGrowthProbeByte(t *testing.T) {
	t.Parallel()
	var staged bytes.Buffer
	written, err := copyVerifiedLocalSpool(context.Background(), &staged, strings.NewReader("abcdef"), 5)
	if err != nil || written != 6 || staged.String() != "abcde" {
		t.Fatalf("copy growth probe = written=%d staged=%q error=%v", written, staged.String(), err)
	}
}

type closeErrorBody struct {
	io.ReadCloser
	closeErr error
}

func (body *closeErrorBody) Close() error {
	closeErr := body.ReadCloser.Close()
	return errors.Join(closeErr, body.closeErr)
}

type cancelAfterFirstReadBody struct {
	cancel  context.CancelFunc
	content []byte
	read    bool
}

func (body *cancelAfterFirstReadBody) Read(buffer []byte) (int, error) {
	if body.read {
		return 0, io.EOF
	}
	body.read = true
	count := copy(buffer, body.content)
	body.cancel()
	return count, nil
}

func (body *cancelAfterFirstReadBody) Close() error { return nil }
