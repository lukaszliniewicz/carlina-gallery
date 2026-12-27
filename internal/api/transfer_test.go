package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSendBodyOutlivesTheServerWriteTimeout(t *testing.T) {
	content := bytes.Repeat([]byte("carlina!"), (3*transferChunkBytes)/8)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		sent, err := sendBody(writer, &slowReader{Reader: bytes.NewReader(content), pause: 200 * time.Millisecond}, int64(len(content)))
		if err != nil || sent != int64(len(content)) {
			t.Errorf("sent %d of %d bytes: %v", sent, len(content), err)
		}
	}))
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	defer server.Close()

	response, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close() //nolint:errcheck
	received, err := io.ReadAll(response.Body)
	if err != nil || !bytes.Equal(received, content) {
		t.Fatalf("received %d of %d bytes: %v", len(received), len(content), err)
	}
}

// slowReader pauses once per megabyte, like a slow disk or a remote source.
type slowReader struct {
	io.Reader
	pause time.Duration
	read  int
}

func (reader *slowReader) Read(buffer []byte) (int, error) {
	before := reader.read / transferChunkBytes
	read, err := reader.Reader.Read(buffer)
	reader.read += read
	if reader.read/transferChunkBytes != before {
		time.Sleep(reader.pause)
	}
	return read, err
}
