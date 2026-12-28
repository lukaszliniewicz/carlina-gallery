package testlibrary

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pages counts the pages of the database, of 8 kB each, that the statements of a
// call read, from memory or not. The number is the same every time, on every
// computer, which the time is not. The plans explain it.
func (library *Library) Pages(t testing.TB, call func(ctx context.Context, pool *pgxpool.Pool) error) (pages int, plans string) {
	t.Helper()
	config := library.Pool.Config()
	config.MaxConns = 1
	config.MinConns = 0
	var all strings.Builder
	config.ConnConfig.OnNotice = func(_ *pgconn.PgConn, notice *pgconn.Notice) {
		if strings.HasPrefix(notice.Message, "duration:") {
			pages += pagesOf(notice.Message)
			all.WriteString(notice.Message + "\n")
		}
	}
	config.AfterConnect = func(ctx context.Context, connection *pgx.Conn) error {
		_, err := connection.Exec(ctx, `
			LOAD 'auto_explain';
			SET auto_explain.log_min_duration = 0;
			SET auto_explain.log_analyze = on;
			SET auto_explain.log_buffers = on;
			SET auto_explain.log_format = text;
			SET auto_explain.log_timing = off;
			SET client_min_messages = log`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := call(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if pages == 0 {
		t.Fatalf("PostgreSQL did not say how many pages it read:\n%s", all.String())
	}
	return pages, all.String()
}

var (
	buffers = regexp.MustCompile(`Buffers: shared ([a-z0-9= ]+)`)
	reads   = regexp.MustCompile(`(?:hit|read)=([0-9]+)`)
)

// pagesOf takes the first line about buffers. It belongs to the whole statement.
func pagesOf(plan string) int {
	total := 0
	if line := buffers.FindStringSubmatch(plan); line != nil {
		for _, count := range reads.FindAllStringSubmatch(line[1], -1) {
			pages, _ := strconv.Atoi(count[1])
			total += pages
		}
	}
	return total
}
