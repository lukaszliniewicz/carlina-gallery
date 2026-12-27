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

func checkProviders(t *testing.T, checker *fakeAIProviderChecker) (log *bytes.Buffer, stop func()) {
	log = &bytes.Buffer{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runAIProviderChecks(ctx, checker, 15*time.Minute, slog.New(slog.NewTextHandler(log, nil)))
	}()
	synctest.Wait()
	return log, func() { cancel(); <-done }
}

func TestAIProvidersAreCheckedAtOnceAndThenRegularly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checker := &fakeAIProviderChecker{results: []providers.ProbeResult{{ProviderKey: "works", Healthy: true, Code: "ok"}}}
		log, stop := checkProviders(t, checker)
		if calls := checker.calls.Load(); calls != 1 {
			t.Fatalf("%d checks at the start, want 1", calls)
		}
		time.Sleep(31 * time.Minute)
		synctest.Wait()
		if calls := checker.calls.Load(); calls != 3 {
			t.Fatalf("%d checks after two intervals, want 3", calls)
		}
		stop()
		if log.Len() != 0 {
			t.Fatalf("log = %s", log)
		}
	})
}

func TestAProviderThatDoesNotWorkIsCheckedAgainSoon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checker := &fakeAIProviderChecker{
			results: []providers.ProbeResult{{ProviderKey: "works", Healthy: true, Code: "ok"}, {ProviderKey: "broken", Code: "provider.unavailable"}},
			err:     errors.New("one outcome was not saved"),
		}
		log, stop := checkProviders(t, checker)
		// After 15 and 45 seconds, 1:45, 3:45, 7:45 and 15:45, and every 15 minutes from then on
		for _, step := range []struct {
			until time.Duration
			calls int32
		}{{time.Minute, 3}, {15 * time.Minute, 7}, {15 * time.Minute, 8}, {30 * time.Minute, 10}} {
			time.Sleep(step.until)
			synctest.Wait()
			if calls := checker.calls.Load(); calls != step.calls {
				t.Fatalf("%d checks, want %d", calls, step.calls)
			}
		}
		stop()
		if text := log.String(); !strings.Contains(text, "provider=broken") || strings.Contains(text, "provider=works") ||
			strings.Count(text, "one outcome was not saved") != 10 {
			t.Fatalf("log = %s", text)
		}
	})
}
