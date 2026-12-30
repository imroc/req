package req

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imroc/req/v3/internal/tests"
)

func TestRetryTransportErrorWithResponseMiddleware(t *testing.T) {
	nop := func(*Client, *Response) error { return nil }
	for _, middleware := range []struct {
		name    string
		request func(*Client) *Request
	}{
		{"none", func(c *Client) *Request { return c.R() }},
		{"client", func(c *Client) *Request { return c.OnAfterResponse(nop).R() }},
		{"request", func(c *Client) *Request { return c.R().OnAfterResponse(nop).OnAfterResponse(nop) }},
		{"digest", func(c *Client) *Request { return c.R().SetDigestAuth("user", "password") }},
	} {
		t.Run(middleware.name, func(t *testing.T) {
			for _, outcome := range []struct {
				name     string
				failures int32
			}{
				{"recovers", 1},
				{"exhausted", 3},
			} {
				t.Run(outcome.name, func(t *testing.T) {
					var requests atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if requests.Add(1) <= outcome.failures {
							panic(http.ErrAbortHandler)
						}
						io.WriteString(w, "ok")
					}))
					defer server.Close()

					hooks := 0
					r := middleware.request(C().SetTimeout(2 * time.Second)).
						SetRetryCount(2).
						SetRetryFixedInterval(0).
						SetRetryHook(func(resp *Response, err error) {
							hooks++
							if !errors.Is(err, io.EOF) {
								t.Errorf("retry hook error = %v, want EOF", err)
							}
							tests.AssertEqual(t, err, resp.Err)
						})

					// POST prevents net/http from replaying an idempotent request
					// itself and hiding whether req's retry loop ran.
					resp, err := r.Post(server.URL)
					if outcome.failures == 1 {
						tests.AssertNoError(t, err)
						tests.AssertEqual(t, "ok", resp.String())
						tests.AssertEqual(t, int32(2), requests.Load())
						tests.AssertEqual(t, 1, r.RetryAttempt)
						tests.AssertEqual(t, 1, hooks)
					} else {
						if !errors.Is(err, io.EOF) {
							t.Errorf("final error = %v, want EOF", err)
						}
						tests.AssertEqual(t, err, resp.Err)
						tests.AssertEqual(t, int32(3), requests.Load())
						tests.AssertEqual(t, 2, r.RetryAttempt)
						tests.AssertEqual(t, 2, hooks)
					}
				})
			}
		})
	}
}

func TestRetryResponseMiddlewareError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer server.Close()

	middlewareErr := errors.New("response middleware failed")
	r := C().R().SetRetryCount(2).
		OnAfterResponse(func(*Client, *Response) error { return middlewareErr }).
		OnAfterResponse(func(*Client, *Response) error {
			t.Error("middleware after a failed middleware must not run")
			return nil
		})
	resp, err := r.Post(server.URL)
	if !errors.Is(err, middlewareErr) {
		t.Errorf("error = %v, want middleware error", err)
	}
	tests.AssertEqual(t, err, resp.Err)
	tests.AssertEqual(t, 0, r.RetryAttempt)
}
