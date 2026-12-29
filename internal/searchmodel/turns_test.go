package searchmodel

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

// The test program also takes the place of the one with the model for texts.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "texts" {
		countTexts()
		return
	}
	os.Exit(m.Run())
}

const timeForAText = 300 * time.Millisecond

// countTexts answers every text with how many there have been.
func countTexts() {
	var numbers [textPieces]int32
	for count := 1; binary.Read(os.Stdin, binary.NativeEndian, &numbers) == nil; count++ {
		time.Sleep(timeForAText)
		_ = json.NewEncoder(os.Stdout).Encode([]int{count})
	}
}

func TestTheModelReadsNoTextThatNobodyWantsAnyMore(t *testing.T) {
	t.Parallel()
	command, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	texts := NewTexts(command, "model", 1)
	t.Cleanup(texts.Close)
	embed := func(ctx context.Context, what string, want float32, wantErr error) {
		t.Helper()
		numbers, err := texts.Embed(ctx, what)
		if !errors.Is(err, wantErr) || err == nil && (len(numbers) != 1 || numbers[0] != want) {
			t.Errorf("%s: %v, %v, want text number %v, %v", what, numbers, err, want, wantErr)
		}
	}
	embed(t.Context(), "the first one", 1, nil)

	// These wait for their turn, until whoever has asked them leaves.
	var asked sync.WaitGroup
	asked.Go(func() { embed(t.Context(), "one that takes its time", 2, nil) })
	time.Sleep(timeForAText / 3)
	left, leave := context.WithCancel(t.Context())
	for range 3 {
		asked.Go(func() { embed(left, "one that is given up", 0, context.Canceled) })
	}
	time.Sleep(timeForAText / 3)
	leave()
	asked.Wait()
	embed(t.Context(), "one that somebody waits for", 3, nil)

	// The model would have to be loaded again if the program ended with its question.
	short, cancel := context.WithTimeout(t.Context(), timeForAText/3)
	defer cancel()
	embed(short, "one that is given up while the model reads it", 0, context.DeadlineExceeded)
	embed(t.Context(), "the last one", 5, nil)
}
