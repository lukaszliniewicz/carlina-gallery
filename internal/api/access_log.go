package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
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

// errorFilter leaves out errors that only say that a request was given up.
// Nothing is wrong then, and nobody waits for the answer. It also keeps the
// address of the database and the name used there out of the log, and what else
// observability.Cause leaves out, such as the names of files.
type errorFilter struct{ slog.Handler }

func (handler errorFilter) Handle(ctx context.Context, record slog.Record) error {
	cancelled := false
	filtered := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)
	record.Attrs(func(attribute slog.Attr) bool {
		if err, ok := attribute.Value.Any().(error); ok {
			cancelled = cancelled || errors.Is(err, context.Canceled)
			var connection *pgconn.ConnectError
			if errors.As(err, &connection) {
				attribute = slog.String(attribute.Key, "the database cannot be reached")
			} else {
				attribute = slog.String(attribute.Key, observability.Cause(err))
			}
		}
		filtered.AddAttrs(attribute)
		return true
	})
	if cancelled {
		return nil
	}
	return handler.Handler.Handle(ctx, filtered)
}
