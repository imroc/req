package http2

import (
	"bytes"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/net/http2/hpack"

	"github.com/imroc/req/v3/internal/transport"
)

// roundTripRawH2Response opens an HTTP/2 ClientConn to an in-process raw H2
// server that replies with the given HPACK header fields and optional body.
func roundTripRawH2Response(t *testing.T, method string, fields []string, endStream bool, body []byte) (*http.Response, []byte) {
	t.Helper()
	if len(fields)%2 != 0 {
		t.Fatalf("odd number of header field elements: %d", len(fields))
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		sc, err := ln.Accept()
		if err != nil {
			return
		}
		defer sc.Close()

		preface := make([]byte, len(ClientPreface))
		if _, err := io.ReadFull(sc, preface); err != nil {
			return
		}
		sf := NewFramer(sc, sc)
		if err := sf.WriteSettings(); err != nil {
			return
		}
		for {
			f, err := sf.ReadFrame()
			if err != nil {
				return
			}
			switch f := f.(type) {
			case *SettingsFrame:
				if !f.IsAck() {
					if err := sf.WriteSettingsAck(); err != nil {
						return
					}
				}
			case *HeadersFrame:
				var hbuf bytes.Buffer
				henc := hpack.NewEncoder(&hbuf)
				if err := henc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"}); err != nil {
					return
				}
				for i := 0; i < len(fields); i += 2 {
					if err := henc.WriteField(hpack.HeaderField{Name: fields[i], Value: fields[i+1]}); err != nil {
						return
					}
				}
				if err := sf.WriteHeaders(HeadersFrameParam{
					StreamID:      f.StreamID,
					BlockFragment: hbuf.Bytes(),
					EndHeaders:    true,
					EndStream:     endStream,
				}); err != nil {
					return
				}
				if !endStream {
					if err := sf.WriteData(f.StreamID, true, body); err != nil {
						return
					}
				}
			}
		}
	}()

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		ln.Close()
		<-serverDone
		t.Fatalf("net.Dial: %v", err)
	}

	cc, err := (&Transport{Options: &transport.Options{}}).NewClientConn(c)
	if err != nil {
		c.Close()
		ln.Close()
		<-serverDone
		t.Fatalf("NewClientConn: %v", err)
	}
	defer func() {
		cc.Close()
		ln.Close()
		<-serverDone
	}()

	req, err := http.NewRequest(method, "https://dummy.tld/", nil)
	if err != nil {
		t.Fatalf("http.NewRequest: %v", err)
	}
	res, err := cc.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	gotBody, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll(res.Body): %v", err)
	}
	return res, gotBody
}

// TestTransportResponseContentLength checks that a Content-Length we cannot
// validate is dropped from the response rather than passed on to the caller,
// who may be forwarding it to an HTTP/1 endpoint.
func TestTransportResponseContentLength(t *testing.T) {
	tests := []struct {
		name     string
		clValues []string
		wantLen  int // -1 means the header is expected to be dropped.
	}{
		{
			name:     "single value",
			clValues: []string{"3"},
			wantLen:  3,
		},
		{
			name:     "identical duplicate values",
			clValues: []string{"3", "3", "3"},
			wantLen:  3,
		},
		{
			name:     "different duplicate values",
			clValues: []string{"3", "1", "3"},
			wantLen:  -1,
		},
		{
			name:     "extraneous whitespace",
			clValues: []string{" 3"},
			wantLen:  -1,
		},
		{
			name:     "trailing whitespace",
			clValues: []string{"3 "},
			wantLen:  -1,
		},
		{
			name:     "identical duplicate values with extraneous whitespace",
			clValues: []string{"3", "3", " 3"},
			wantLen:  -1,
		},
		{
			name:     "plus sign",
			clValues: []string{"+3"},
			wantLen:  -1,
		},
		{
			name:     "negative value",
			clValues: []string{"-1"},
			wantLen:  -1,
		},
		{
			name:     "non-numeric",
			clValues: []string{"abc"},
			wantLen:  -1,
		},
		{
			name:     "empty value",
			clValues: []string{""},
			wantLen:  -1,
		},
		{
			name:     "comma-separated values",
			clValues: []string{"3, 3"},
			wantLen:  -1,
		},
		{
			name:    "no header",
			wantLen: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fields []string
			for _, val := range tt.clValues {
				fields = append(fields, "content-length", val)
			}
			body := slices.Repeat([]byte("a"), max(tt.wantLen, 1))
			res, gotBody := roundTripRawH2Response(t, http.MethodGet, fields, false, body)

			if !bytes.Equal(gotBody, body) {
				t.Errorf("got body = %q, want %q", gotBody, body)
			}
			if res.ContentLength != int64(tt.wantLen) {
				t.Errorf("got ContentLength = %d, want %d", res.ContentLength, tt.wantLen)
			}
			var wantHeader []string
			if tt.wantLen >= 0 {
				wantHeader = []string{strconv.FormatInt(int64(tt.wantLen), 10)}
			}
			if got := res.Header["Content-Length"]; !slices.Equal(got, wantHeader) {
				t.Errorf("got Header[%q] = %q, want %q", "Content-Length", got, wantHeader)
			}
		})
	}
}

func TestTransportResponseContentLengthEndStream(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		clValues   []string
		wantLen    int64
		wantHeader []string
	}{
		{
			name:       "GET with conflicting content-length and END_STREAM",
			method:     http.MethodGet,
			clValues:   []string{"3", "5"},
			wantLen:    0,
			wantHeader: nil,
		},
		{
			name:       "GET with unparseable content-length and END_STREAM",
			method:     http.MethodGet,
			clValues:   []string{"abc"},
			wantLen:    0,
			wantHeader: nil,
		},
		{
			name:       "GET with identical duplicate zero content-length and END_STREAM",
			method:     http.MethodGet,
			clValues:   []string{"0", "0"},
			wantLen:    0,
			wantHeader: []string{"0"},
		},
		{
			name:       "HEAD with conflicting content-length and END_STREAM",
			method:     http.MethodHead,
			clValues:   []string{"3", "5"},
			wantLen:    -1,
			wantHeader: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fields []string
			for _, val := range tt.clValues {
				fields = append(fields, "content-length", val)
			}
			res, gotBody := roundTripRawH2Response(t, tt.method, fields, true, nil)

			if len(gotBody) != 0 {
				t.Errorf("got body = %q, want empty", gotBody)
			}
			if res.ContentLength != tt.wantLen {
				t.Errorf("got ContentLength = %d, want %d", res.ContentLength, tt.wantLen)
			}
			if got := res.Header["Content-Length"]; !slices.Equal(got, tt.wantHeader) {
				t.Errorf("got Header[%q] = %q, want %q", "Content-Length", got, tt.wantHeader)
			}
		})
	}
}

// TestTransportResponseConnHeaders checks that connection-related headers,
// which are not valid in HTTP/2 and which an HTTP/1 endpoint may use for
// framing, are dropped from the response.
func TestTransportResponseConnHeaders(t *testing.T) {
	tests := []struct {
		name       string
		fields     []string
		wantHeader http.Header
	}{
		{
			name:       "unaffected header",
			fields:     []string{"content-type", "text/plain"},
			wantHeader: http.Header{"Content-Type": {"text/plain"}},
		},
		{
			name:   "transfer-encoding",
			fields: []string{"transfer-encoding", "chunked"},
		},
		{
			name:   "transfer-encoding alongside invalid content-length",
			fields: []string{"content-length", "-1", "transfer-encoding", "chunked"},
		},
		{
			name:       "transfer-encoding alongside valid content-length",
			fields:     []string{"content-length", "4", "transfer-encoding", "chunked"},
			wantHeader: http.Header{"Content-Length": {"4"}},
		},
		{
			name:   "connection and keep-alive",
			fields: []string{"connection", "keep-alive", "keep-alive", "timeout=5"},
		},
		{
			name:   "proxy-connection",
			fields: []string{"proxy-connection", "keep-alive"},
		},
		{
			name:   "upgrade",
			fields: []string{"upgrade", "websocket"},
		},
		{
			name: "all connection-specific headers stripped while preserving others",
			fields: []string{
				"x-custom", "ok",
				"connection", "close",
				"keep-alive", "timeout=5",
				"proxy-connection", "keep-alive",
				"transfer-encoding", "chunked",
				"upgrade", "h2c",
			},
			wantHeader: http.Header{"X-Custom": {"ok"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, gotBody := roundTripRawH2Response(t, http.MethodGet, tt.fields, false, []byte("body"))

			if string(gotBody) != "body" {
				t.Errorf("got body = %q, want %q", gotBody, "body")
			}
			if !maps.EqualFunc(res.Header, tt.wantHeader, slices.Equal) {
				t.Errorf("got Header = %q, want %q", res.Header, tt.wantHeader)
			}
		})
	}
}
