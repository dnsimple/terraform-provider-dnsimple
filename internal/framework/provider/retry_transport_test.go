package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testRetryTransport(base http.RoundTripper) *retryTransport {
	return &retryTransport{Base: base, MaxRetries: 3, InitialDelay: time.Millisecond}
}

func newTestRequest(t *testing.T, ctx context.Context, method string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, "https://api.dnsimple.test/v2/whoami", body)
	require.NoError(t, err)
	return req
}

// startGoAwayServer starts a cleartext HTTP/2 server whose first connection accepts one
// request, sends a GOAWAY that includes it, and closes without responding. This is how
// the API edge behaves when it recycles a connection with a request in flight. Every
// later connection is served normally.
func startGoAwayServer(t *testing.T) (url string, connections *atomic.Int32) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	// Closing the accepted connections as well as the listener ends the goroutines
	// serving them, so a test leaves no sockets or goroutines behind.
	var (
		mu       sync.Mutex
		accepted []net.Conn
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range accepted {
			_ = conn.Close()
		}
	})

	connections = &atomic.Int32{}
	h2 := &http2.Server{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"data":{}}`)
	})

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, conn)
			mu.Unlock()

			if connections.Add(1) == 1 {
				go goAwayAndClose(conn)
			} else {
				go h2.ServeConn(conn, &http2.ServeConnOpts{Handler: handler})
			}
		}
	}()

	return "http://" + ln.Addr().String() + "/v2/whoami", connections
}

func goAwayAndClose(conn net.Conn) {
	defer conn.Close()

	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil {
		return
	}

	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		return
	}

	for {
		frame, err := fr.ReadFrame()
		if err != nil {
			return
		}
		if headers, ok := frame.(*http2.HeadersFrame); ok {
			// LastStreamID covers the request, promising the client it will be answered.
			if err := fr.WriteGoAway(headers.StreamID, http2.ErrCodeNo, nil); err != nil {
				return
			}
			break
		}
	}

	// Half-close and drain, so the client reads the GOAWAY and then a clean EOF rather
	// than a reset that could discard the GOAWAY frame.
	_ = conn.(*net.TCPConn).CloseWrite()
	_, _ = io.Copy(io.Discard, conn)
}

func h2cTransport(t *testing.T) *http.Transport {
	t.Helper()
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	tr := &http.Transport{Protocols: &protocols}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}

func TestRetryTransport_GoAwayWithoutRetryFails(t *testing.T) {
	url, _ := startGoAwayServer(t)
	client := &http.Client{Transport: h2cTransport(t), Timeout: 5 * time.Second}

	_, err := client.Get(url)

	// Guards the reproduction: Go's own transport does not replay this request.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server sent GOAWAY and closed the connection")
}

func TestRetryTransport_GoAwayIsRetried(t *testing.T) {
	url, connections := startGoAwayServer(t)
	client := &http.Client{Transport: testRetryTransport(h2cTransport(t)), Timeout: 5 * time.Second}

	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(2), connections.Load())
}

func TestRetryTransport_RetriesReplayableMethods(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			var calls int
			rt := testRetryTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls < 3 {
					return nil, errors.New("connection lost")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}))

			resp, err := rt.RoundTrip(newTestRequest(t, context.Background(), method, nil))

			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, 3, calls)
		})
	}
}

func TestRetryTransport_DoesNotRetryWrites(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			var calls int
			rt := testRetryTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("connection lost")
			}))

			_, err := rt.RoundTrip(newTestRequest(t, context.Background(), method, strings.NewReader(`{}`)))

			require.Error(t, err)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestRetryTransport_DoesNotRetryResponses(t *testing.T) {
	var calls int
	rt := testRetryTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}))

	resp, err := rt.RoundTrip(newTestRequest(t, context.Background(), http.MethodGet, nil))

	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, 1, calls)
}

func TestRetryTransport_ReturnsLastErrorWhenRetriesExhausted(t *testing.T) {
	var calls int
	rt := testRetryTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("connection lost")
	}))

	_, err := rt.RoundTrip(newTestRequest(t, context.Background(), http.MethodGet, nil))

	require.EqualError(t, err, "connection lost")
	assert.Equal(t, 4, calls, "one attempt plus MaxRetries retries")
}

func TestRetryTransport_StopsWhenContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	rt := testRetryTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		cancel()
		return nil, errors.New("connection lost")
	}))

	_, err := rt.RoundTrip(newTestRequest(t, ctx, http.MethodGet, nil))

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "connection lost")
	assert.Equal(t, 1, calls)
}

func TestRetryTransport_ReportsDeadlineHitDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	var calls int
	rt := &retryTransport{
		Base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return nil, errors.New("connection lost")
		}),
		MaxRetries:   3,
		InitialDelay: time.Minute,
	}

	_, err := rt.RoundTrip(newTestRequest(t, ctx, http.MethodGet, nil))

	// Both the cause and the deadline it ran into are reported.
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "connection lost")
	assert.Equal(t, 1, calls)
}

func TestRetryTransport_DoesNotOpenBodyWhenContextEndsDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rt := &retryTransport{
		Base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			cancel()
			return nil, errors.New("connection lost")
		}),
		MaxRetries:   3,
		InitialDelay: time.Minute,
	}

	req := newTestRequest(t, context.Background(), http.MethodGet, strings.NewReader("payload"))
	req = req.WithContext(ctx)
	getBody := req.GetBody
	var opened int
	req.GetBody = func() (io.ReadCloser, error) {
		opened++
		return getBody()
	}

	_, err := rt.RoundTrip(req)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, opened, "a body opened for a retry that never runs would never be closed")
}

// countingTransport counts the requests passed to the wrapped transport.
type countingTransport struct {
	base  http.RoundTripper
	calls atomic.Int32
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return c.base.RoundTrip(req)
}

func TestRetryTransport_DoesNotRetryPermanentErrors(t *testing.T) {
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(tlsServer.Close)

	tests := []struct {
		name    string
		request func(t *testing.T) *http.Request
	}{
		{
			// The test server's certificate is signed by a CA the client does not trust,
			// as with a proxy that re-signs traffic.
			name: "untrusted TLS certificate",
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequest(http.MethodGet, tlsServer.URL, nil)
				require.NoError(t, err)
				return req
			},
		},
		{
			name: "unsupported protocol scheme",
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequest(http.MethodGet, "ftp://api.dnsimple.test/v2/whoami", nil)
				require.NoError(t, err)
				return req
			},
		},
		{
			name: "invalid header value",
			request: func(t *testing.T) *http.Request {
				req, err := http.NewRequest(http.MethodGet, tlsServer.URL, nil)
				require.NoError(t, err)
				req.Header.Set("X-Test", "line\nbreak")
				return req
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := &http.Transport{}
			t.Cleanup(tr.CloseIdleConnections)
			counter := &countingTransport{base: tr}

			_, err := testRetryTransport(counter).RoundTrip(tt.request(t))

			require.Error(t, err)
			assert.False(t, isRetryableTransportError(err), "error should be permanent: %v", err)
			assert.Equal(t, int32(1), counter.calls.Load())
		})
	}
}

func TestWithJitter(t *testing.T) {
	assert.Equal(t, time.Duration(0), withJitter(0))
	for range 100 {
		got := withJitter(time.Second)
		assert.GreaterOrEqual(t, got, 500*time.Millisecond)
		assert.LessOrEqual(t, got, time.Second)
	}
}

func TestRetryTransport_ReplaysBodyOnRetry(t *testing.T) {
	var bodies []string
	rt := testRetryTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		bodies = append(bodies, string(b))
		if len(bodies) == 1 {
			return nil, errors.New("connection lost")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))

	_, err := rt.RoundTrip(newTestRequest(t, context.Background(), http.MethodGet, strings.NewReader("payload")))

	require.NoError(t, err)
	assert.Equal(t, []string{"payload", "payload"}, bodies)
}

func TestRetryTransport_DoesNotRetryUnreplayableBody(t *testing.T) {
	var calls int
	rt := testRetryTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("connection lost")
	}))

	// A plain io.Reader gives the request no GetBody, so its body cannot be rewound.
	req := newTestRequest(t, context.Background(), http.MethodGet, io.MultiReader(strings.NewReader("payload")))
	_, err := rt.RoundTrip(req)

	require.EqualError(t, err, "connection lost")
	assert.Equal(t, 1, calls)
}
