package req

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A broken download must not be retried into a writer that already holds part
// of the body.
func TestNoRetryAfterPartialOutput(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		if requests.Add(1) == 1 {
			fmt.Fprint(w, "0123")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		fmt.Fprint(w, "0123456789")
	}))
	defer server.Close()

	var buf bytes.Buffer
	_, err := C().R().SetRetryCount(3).SetOutput(&buf).Get(server.URL)
	if err == nil {
		t.Errorf("no error, output %q", buf.String())
	}
	if buf.String() != "0123" {
		t.Errorf("output = %q, want %q", buf.String(), "0123")
	}
}
