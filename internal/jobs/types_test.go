package jobs

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestOptionsNormalizeAndRetryDelay(t *testing.T) {
	t.Parallel()

	defaults, err := (Options{}).normalized()
	if err != nil {
		t.Fatalf("Options.normalized() error = %v", err)
	}
	if defaults.LeaseDuration != 30*time.Second || defaults.RetryBase != time.Second ||
		defaults.RetryMax != 15*time.Minute || defaults.ReapLimit != 100 {
		t.Fatalf("defaults = %+v", defaults)
	}

	bounded, err := (Options{RetryBase: time.Second, RetryMax: 5 * time.Second}).normalized()
	if err != nil {
		t.Fatalf("bounded options error = %v", err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for index, expected := range want {
		if got := bounded.RetryDelay(int16(index + 1)); got != expected {
			t.Errorf("RetryDelay(%d) = %s, want %s", index+1, got, expected)
		}
	}
}

func TestOptionsRejectUnsafeBounds(t *testing.T) {
	t.Parallel()

	tests := []Options{
		{LeaseDuration: time.Microsecond},
		{RetryBase: time.Microsecond},
		{RetryBase: 2 * time.Second, RetryMax: time.Second},
		{ReapLimit: 1001},
	}
	for _, options := range tests {
		if _, err := options.normalized(); err == nil {
			t.Errorf("Options.normalized(%+v) error = nil", options)
		}
	}
}

func TestNormalizeEnqueueCanonicalizesObject(t *testing.T) {
	t.Parallel()

	request, err := normalizeEnqueue(EnqueueRequest{
		Queue:          "media.high",
		Kind:           "derivative.generate",
		Payload:        json.RawMessage(`{ "z": 2, "a": 1 }`),
		IdempotencyKey: "  derivative:one  ",
	})
	if err != nil {
		t.Fatalf("normalizeEnqueue() error = %v", err)
	}
	if string(request.Payload) != `{"a":1,"z":2}` {
		t.Errorf("Payload = %s", request.Payload)
	}
	if request.IdempotencyKey != "derivative:one" || request.MaxAttempts != 5 {
		t.Errorf("request = %+v", request)
	}
}

func TestNormalizeProgressRequiresBoundedJSONObject(t *testing.T) {
	t.Parallel()

	progress, err := normalizeProgress(json.RawMessage(`{ "z": 2, "a": 1 }`))
	if err != nil || string(progress) != `{"a":1,"z":2}` {
		t.Fatalf("normalizeProgress() = %s, %v", progress, err)
	}
	for _, input := range []json.RawMessage{
		json.RawMessage(`[]`),
		json.RawMessage(`not json`),
		json.RawMessage(`{"` + strings.Repeat("a", maxProgressBytes) + `":1}`),
	} {
		if _, err := normalizeProgress(input); err == nil {
			t.Errorf("normalizeProgress(%q) error = nil", input)
		}
	}
}

func TestInputValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		run  func() error
		want string
	}{
		{
			name: "queue",
			run: func() error {
				_, err := normalizeEnqueue(EnqueueRequest{Queue: "Bad Queue", Kind: "scan"})
				return err
			},
			want: "queue",
		},
		{
			name: "payload array",
			run: func() error {
				_, err := normalizeEnqueue(EnqueueRequest{Queue: "catalog", Kind: "scan", Payload: json.RawMessage(`[]`)})
				return err
			},
			want: "JSON object",
		},
		{
			name: "attempts",
			run: func() error {
				_, err := normalizeEnqueue(EnqueueRequest{Queue: "catalog", Kind: "scan", MaxAttempts: 101})
				return err
			},
			want: "max attempts",
		},
		{
			name: "failure code",
			run: func() error {
				_, err := normalizeFailure(Failure{Code: "HTTP 500"})
				return err
			},
			want: "failure code",
		},
		{
			name: "failure message",
			run: func() error {
				_, err := normalizeFailure(Failure{Code: "failed", Message: strings.Repeat("x", maxMessageRunes+1)})
				return err
			},
			want: "must not exceed",
		},
		{
			name: "event aggregate",
			run: func() error {
				_, err := normalizeEvent(NewEvent{Topic: "job.done", AggregateType: "job", AggregateID: ""})
				return err
			},
			want: "aggregate ID",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := test.run()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want containing %q", err, test.want)
			}
		})
	}
}
