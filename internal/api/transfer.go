package api

import (
	"io"
	"net/http"
	"time"
)

const (
	transferChunkBytes = 1 << 20
	// A client gets this long for each chunk, so a slow download may take as
	// long as it needs and one that has stopped does not hold a connection.
	transferChunkTimeout = time.Minute

	// Browsers may keep pictures, but have to ask every time whether the person
	// may still see them. The answer is usually an empty 304.
	revalidatedCacheControl = "private, no-cache"
)

// sendBody streams a response body of known length. The server's own write
// timeout covers a whole response and would cut large files off.
func sendBody(writer http.ResponseWriter, body io.Reader, length int64) (int64, error) {
	controller := http.NewResponseController(writer)
	var sent int64
	for sent < length {
		// Test recorders have no deadline to set.
		_ = controller.SetWriteDeadline(time.Now().Add(transferChunkTimeout))
		written, err := io.CopyN(writer, body, min(length-sent, transferChunkBytes))
		sent += written
		if err != nil {
			return sent, err
		}
	}
	return sent, nil
}
