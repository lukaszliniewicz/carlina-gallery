package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

type fakeAIProviderChecker struct {
	calls   atomic.Int32
	results []providers.ProbeResult
	err     error
}

func (checker *fakeAIProviderChecker) CheckAll(context.Context) ([]providers.ProbeResult, error) {
	checker.calls.Add(1)
	return checker.results, checker.err
}

func TestAIProvidersAreCheckedAtOnceAndThenRegularly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		checker := &fakeAIProviderChecker{
			results: []providers.ProbeResult{{ProviderKey: "works", Healthy: true, Code: "ok"}, {ProviderKey: "broken", Code: "provider.unavailable"}},
			err:     errors.New("one outcome was not saved"),
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runAIProviderChecks(ctx, checker, 15*time.Minute, slog.New(slog.NewTextHandler(&log, nil)))
		}()
		synctest.Wait()
		if calls := checker.calls.Load(); calls != 1 {
			t.Fatalf("%d checks at the start, want 1", calls)
		}
		time.Sleep(31 * time.Minute)
		synctest.Wait()
		if calls := checker.calls.Load(); calls != 3 {
			t.Fatalf("%d checks after two intervals, want 3", calls)
		}
		cancel()
		<-done
		if text := log.String(); !strings.Contains(text, "provider=broken") || strings.Contains(text, "provider=works") ||
			strings.Count(text, "one outcome was not saved") != 3 {
			t.Fatalf("log = %s", text)
		}
	})
}
