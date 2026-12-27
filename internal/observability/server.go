package observability

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"runtime/pprof"
	"strconv"
	"sync"
	"time"
)

// StartServer opens an unauthenticated private diagnostics listener. It must not
// be reverse-proxied publicly; callers leave the address empty by default.
func StartServer(ctx context.Context, address string, registry *Registry, profiles bool) (func(), error) {
	noop := func() {}
	if address == "" || registry == nil {
		return noop, nil
	}
	host, port, err := net.SplitHostPort(address)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || (!ip.IsLoopback() && !ip.IsUnspecified()) {
		return noop, fmt.Errorf("invalid observability listen address")
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 0 || number > 65535 {
		return noop, fmt.Errorf("invalid observability listen address")
	}
	if ctx == nil {
		return noop, fmt.Errorf("invalid observability context")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return noop, fmt.Errorf("bind observability listener failed")
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", registry.Handler())
	if profiles {
		semaphore := make(chan struct{}, 1)
		for _, name := range []string{"profile", "goroutine", "heap"} {
			mux.HandleFunc("/debug/pprof/"+name, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", "GET")
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				query, err := parseProfileQuery(r, name)
				if err != nil {
					http.Error(w, "invalid profile query", http.StatusBadRequest)
					return
				}
				select {
				case semaphore <- struct{}{}:
					defer func() { <-semaphore }()
				default:
					http.Error(w, "profile busy", http.StatusServiceUnavailable)
					return
				}
				if name != "profile" {
					w.Header().Set("Content-Type", "application/octet-stream")
					_ = pprof.Lookup(name).WriteTo(w, query)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				if err := pprof.StartCPUProfile(w); err != nil {
					http.Error(w, "profile unavailable", http.StatusServiceUnavailable)
					return
				}
				defer pprof.StopCPUProfile()
				timer := time.NewTimer(time.Duration(query) * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-r.Context().Done():
				}
			})
		}
	}
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8 * 1024, BaseContext: func(net.Listener) context.Context { return ctx }}
	var once sync.Once
	done := make(chan struct{})
	shutdown := func() {
		once.Do(func() {
			defer close(done)
			bounded, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if server.Shutdown(bounded) != nil {
				_ = server.Close()
			}
		})
	}
	go func() { _ = server.Serve(listener); shutdown() }()
	go func() {
		select {
		case <-ctx.Done():
			shutdown()
		case <-done:
		}
	}()
	return shutdown, nil
}
func parseProfileQuery(r *http.Request, name string) (int, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, err
	}
	key, defaultValue, maximum := "debug", 0, 1
	if name == "profile" {
		key, defaultValue, maximum = "seconds", 10, 30
	}
	if len(query) == 0 {
		return defaultValue, nil
	}
	if len(query) != 1 || len(query[key]) != 1 {
		return 0, fmt.Errorf("invalid profile query")
	}
	value, err := strconv.Atoi(query[key][0])
	if err != nil || value < 0 || value > maximum || (name == "profile" && value == 0) {
		return 0, fmt.Errorf("invalid profile query")
	}
	return value, nil
}
