package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// Bounds on replaying a read-only request whose connection failed underneath it.
//
// The failures this covers are momentary: the API edge recycles HTTP/2 connections after
// a number of requests, and a request in flight at that moment can be lost. A new
// connection is normally available immediately, so a few short attempts are enough, and
// a longer budget would only delay reporting a real outage.
const (
	defaultTransportMaxRetries   = 3
	defaultTransportInitialDelay = 250 * time.Millisecond
	defaultTransportMaxDelay     = 2 * time.Second
)

var errBodyNotReplayable = errors.New("request body cannot be replayed")

// retryTransport replays read-only requests that fail before any response is received.
//
// Go's HTTP/2 client replays a request on its own only when the server's GOAWAY says the
// request was never processed. When the server instead accepts a request in its GOAWAY
// and then closes the connection without answering it, the client returns
// "http2: server sent GOAWAY and closed the connection" to the caller. The provider then
// fails the plan or apply over a GET that is safe to send again.
//
// Only GET, HEAD and OPTIONS are replayed. They have no side effects, so sending one
// twice cannot change anything even if the server did process the first attempt. Writes
// are never replayed: whether a lost POST or DELETE took effect is unknown, and
// repeating it could, for example, register a domain twice.
//
// Only transport errors are retried. Any response the server sends, including a 5xx or a
// 429, is returned unchanged so that existing error handling still sees it.
type retryTransport struct {
	Base         http.RoundTripper
	MaxRetries   int
	InitialDelay time.Duration
	MaxDelay     time.Duration
}

func newRetryTransport(base http.RoundTripper) *retryTransport {
	return &retryTransport{
		Base:         base,
		MaxRetries:   defaultTransportMaxRetries,
		InitialDelay: defaultTransportInitialDelay,
		MaxDelay:     defaultTransportMaxDelay,
	}
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}

	if !isReplayableMethod(req.Method) {
		return base.RoundTrip(req)
	}

	ctx := req.Context()
	delay := t.InitialDelay

	resp, err := base.RoundTrip(req)
	for attempt := 1; err != nil && attempt <= t.MaxRetries; attempt++ {
		// A cancelled or expired request must not be retried: the caller has given up.
		if ctx.Err() != nil {
			return nil, err
		}

		retryReq, cloneErr := cloneForRetry(req)
		if cloneErr != nil {
			// The body cannot be replayed, so report the original failure.
			return nil, err
		}

		tflog.Warn(ctx, "retrying read-only request after connection failure", map[string]interface{}{
			"method":  req.Method,
			"url":     req.URL.Redacted(),
			"attempt": attempt,
			"error":   err.Error(),
		})

		if waitErr := sleepWithContext(ctx, delay); waitErr != nil {
			return nil, err
		}
		delay = min(delay*2, t.MaxDelay)

		resp, err = base.RoundTrip(retryReq)
	}

	return resp, err
}

func isReplayableMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// cloneForRetry copies req for another attempt, since a RoundTripper must not modify the
// request it was given, and rewinds the body when there is one.
func cloneForRetry(req *http.Request) (*http.Request, error) {
	clone := req.Clone(req.Context())

	if req.Body == nil || req.Body == http.NoBody {
		return clone, nil
	}
	if req.GetBody == nil {
		return nil, errBodyNotReplayable
	}

	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	clone.Body = body

	return clone, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
