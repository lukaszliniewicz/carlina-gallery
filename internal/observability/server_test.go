package observability

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func unusedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}
func TestServerExplicitListenerLifecycleAndDefaultMuxExclusion(t *testing.T) {
	originalMux := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	t.Cleanup(func() { http.DefaultServeMux = originalMux })
	http.DefaultServeMux.HandleFunc("/observability-test-default-secret", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "private") })
	r := testRegistry(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	address := unusedAddress(t)
	shutdown, err := StartServer(ctx, address, r, false)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown()
	client := &http.Client{Timeout: time.Second}
	for _, path := range []string{"/metrics", "/debug/pprof/heap", "/debug/pprof/profile", "/debug/pprof/cmdline", "/observability-test-default-secret"} {
		response, err := client.Get("http://" + address + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		want := 404
		if path == "/metrics" {
			want = 200
		}
		if response.StatusCode != want {
			t.Fatalf("%s status %d", path, response.StatusCode)
		}
	}
	cancel()
	deadline := time.Now().Add(time.Second)
	for {
		response, err := client.Get("http://" + address + "/metrics")
		if err != nil {
			break
		}
		_ = response.Body.Close()
		if time.Now().After(deadline) {
			t.Fatal("context cancellation did not close listener")
		}
		time.Sleep(10 * time.Millisecond)
	}
	shutdown()
	shutdown()
	if response, err := client.Get("http://" + address + "/metrics"); err == nil {
		_ = response.Body.Close()
		t.Fatal("cancelled listener still accepts connections")
	}
	// The public interface also permits the OS to choose an ephemeral port.
	stop, err := StartServer(context.Background(), "127.0.0.1:0", r, false)
	if err != nil {
		t.Fatal(err)
	}
	stop()
}
func TestServerBindValidationAndRedactedErrors(t *testing.T) {
	r := testRegistry(t)
	for _, address := range []string{"localhost:1234", ":1234", "private-secret.invalid:22", "127.0.0.1:70000"} {
		_, err := StartServer(context.Background(), address, r, false)
		if err == nil || strings.Contains(err.Error(), address) {
			t.Fatalf("bind error %v", err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, err = StartServer(context.Background(), listener.Addr().String(), r, false)
	if err == nil || strings.Contains(err.Error(), listener.Addr().String()) {
		t.Fatalf("bind collision error %v", err)
	}
}
func TestProfileQueryBounds(t *testing.T) {
	for _, test := range []struct {
		name, query string
		valid       bool
		value       int
	}{
		{"profile", "", true, 10}, {"profile", "?seconds=1", true, 1}, {"profile", "?seconds=30", true, 30}, {"profile", "?seconds=0", false, 0}, {"profile", "?seconds=31", false, 0}, {"profile", "?seconds=1&seconds=2", false, 0}, {"profile", "?seconds=1;private=x", false, 0}, {"profile", "?debug=1", false, 0},
		{"heap", "", true, 0}, {"heap", "?debug=1", true, 1}, {"heap", "?gc=1", false, 0}, {"heap", "?debug=2", false, 0}, {"goroutine", "?debug=1", true, 1},
	} {
		value, err := parseProfileQuery(httptest.NewRequest("GET", "/"+test.query, nil), test.name)
		if (err == nil) != test.valid || test.valid && value != test.value {
			t.Fatalf("%s %s got %d, %v", test.name, test.query, value, err)
		}
	}
}
func TestProfilesOnlyExposeBoundedExplicitHandlers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	address := unusedAddress(t)
	stop, err := StartServer(ctx, address, testRegistry(t), true)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := &http.Client{Timeout: 2 * time.Second}
	for _, test := range []struct {
		method, path string
		status       int
	}{{"POST", "/debug/pprof/heap", 405}, {"GET", "/debug/pprof/heap?gc=1", 400}, {"GET", "/debug/pprof/goroutine?debug=2", 400}, {"GET", "/debug/pprof/profile?seconds=31", 400}, {"GET", "/debug/pprof/trace", 404}, {"GET", "/debug/pprof/symbol", 404}, {"GET", "/debug/pprof/cmdline", 404}, {"GET", "/debug/pprof/heap", 200}, {"GET", "/debug/pprof/goroutine?debug=1", 200}} {
		request, _ := http.NewRequest(test.method, "http://"+address+test.path, nil)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != test.status {
			t.Fatalf("%s %s status %d", test.method, test.path, response.StatusCode)
		}
	}
}

func TestCPUProfileConcurrencyIsOne(t *testing.T) {
	address := unusedAddress(t)
	stop, err := StartServer(context.Background(), address, testRegistry(t), true)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := &http.Client{Timeout: 3 * time.Second}
	start := make(chan struct{})
	statuses := make(chan int, 2)
	for range 2 {
		go func() {
			<-start
			response, err := client.Get("http://" + address + "/debug/pprof/profile?seconds=1")
			if err != nil {
				statuses <- 0
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			statuses <- response.StatusCode
		}()
	}
	close(start)
	got := map[int]int{}
	for range 2 {
		select {
		case status := <-statuses:
			got[status]++
		case <-time.After(4 * time.Second):
			t.Fatal("CPU profile exceeded request bound")
		}
	}
	if got[http.StatusOK] != 1 || got[http.StatusServiceUnavailable] != 1 {
		t.Fatalf("concurrent profile statuses %v", got)
	}
}
