package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// statusClientClosedRequest is what the log shows for a request that the
// browser gave up, for example because somebody scrolled on.
const statusClientClosedRequest = 499

func accessLog(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started := time.Now()
		recorder := &responseRecorder{ResponseWriter: writer}
		next.ServeHTTP(recorder, request)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		if status >= http.StatusInternalServerError && errors.Is(request.Context().Err(), context.Canceled) {
			status = statusClientClosedRequest
		}
		logger.Info("http request",
			"request_id", requestID(request),
			"method", request.Method,
			"path", request.URL.Path,
			"status", status,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	})
}

// withoutCancellations leaves out errors that only say that a request was
// given up. Nothing is wrong then, and nobody waits for the answer.
type withoutCancellations struct{ slog.Handler }

func (handler withoutCancellations) Handle(ctx context.Context, record slog.Record) error {
	cancelled := false
	record.Attrs(func(attribute slog.Attr) bool {
		err, ok := attribute.Value.Any().(error)
		cancelled = ok && errors.Is(err, context.Canceled)
		return !cancelled
	})
	if cancelled {
		return nil
	}
	return handler.Handler.Handle(ctx, record)
}
