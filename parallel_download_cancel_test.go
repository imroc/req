package req

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParallelDownloadLifecycle(t *testing.T) {
	const data = "0123456789"
	failure := errors.New("segment failed")
	for _, tc := range []struct {
		name string
		size int
		want error
	}{
		{"cancel during dispatch", 10, context.Canceled},
		{"cancel after dispatch", 2, context.Canceled},
		{"partial failure", 10, failure},
		{"ordered output", 10, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			deadline := time.After(3 * time.Second)
			started := make(chan struct{}, len(data))
			first := make(chan struct{})
			release := make(chan struct{})
			var active atomic.Int32
			client := C()
			client.GetClient().Transport = HttpRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodHead {
					return &http.Response{StatusCode: 200, ContentLength: int64(tc.size), Body: http.NoBody}, nil
				}
				var i, end int
				if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &i, &end); err != nil ||
					r.Method != http.MethodGet || i != end || i < 0 || i >= tc.size {
					return nil, fmt.Errorf("unexpected request %s %q", r.Method, r.Header.Get("Range"))
				}
				active.Add(1)
				defer active.Add(-1)
				if i == 0 {
					close(first)
				} else if i == 1 {
					select {
					case <-first:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				if i <= 2 {
					started <- struct{}{}
				}
				// For failure, only the failing worker can release its peer.
				switch {
				case tc.want == context.Canceled || i == 0 && tc.want == failure:
					<-r.Context().Done()
					return nil, r.Context().Err()
				case i == 0 || i == 2 && tc.want == failure:
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-release:
						if i == 2 {
							return nil, failure
						}
					}
				}
				return &http.Response{
					StatusCode: http.StatusPartialContent, ContentLength: 1,
					Body: io.NopCloser(strings.NewReader(data[i : i+1])),
				}, nil
			})

			root := t.TempDir()
			var out bytes.Buffer
			pd := client.NewParallelDownload("https://download.invalid/file").
				SetConcurrency(2).SetSegmentSize(1).SetTempRootDir(root).SetOutput(&out)
			done := make(chan error, 1)
			go func() { done <- pd.Do(ctx) }()

			// Starting segment two proves segment one finished before zero.
			wantStarted := 3
			if tc.want == context.Canceled {
				wantStarted = 2
			}
			for range wantStarted {
				select {
				case <-started:
				case err := <-done:
					t.Fatalf("early return: %v", err)
				case <-deadline:
					t.Fatal("workers did not start")
				}
			}
			if tc.want == context.Canceled {
				cancel()
			} else {
				close(release)
			}
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) {
					t.Fatalf("Do returned %v, want %v", err, tc.want)
				}
			case <-deadline:
				t.Fatal("Do did not return")
			}
			if n := active.Load(); n != 0 {
				t.Errorf("%d requests still active", n)
			}
			if tc.want == nil && out.String() != data {
				t.Errorf("output = %q, want %q", out.String(), data)
			}
			if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
				t.Errorf("temporary files after Do: %v, err = %v", files, err)
			}
		})
	}
}
