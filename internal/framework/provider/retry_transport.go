package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// Bounds on replaying a read-only request whose connection failed underneath it.
//
// The failures this covers are momentary: the API edge recycles HTTP/2 connections after
// a number of requests, and a request in flight at that moment can be lost. A new
// connection is normally available immediately, so a few short attempts are enough, and
// a longer budget would only delay reporting a real outage. The delay doubles on each
// retry, so the defaults wait roughly 250ms, 500ms and 1s, before jitter.
const (
	defaultTransportMaxRetries   = 3
	defaultTransportInitialDelay = 250 * time.Millisecond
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
// Only transport errors are retried, and only those a new attempt could fix (see
// isRetryableTransportError). Any response the server sends, including a 5xx or a 429, is
// returned unchanged so that existing error handling still sees it.
type retryTransport struct {
	Base         http.RoundTripper
	MaxRetries   int
	InitialDelay time.Duration
}

func newRetryTransport(base http.RoundTripper) *retryTransport {
	return &retryTransport{
		Base:         base,
		MaxRetries:   defaultTransportMaxRetries,
		InitialDelay: defaultTransportInitialDelay,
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
		if !isRetryableTransportError(err) || !canReplayBody(req) {
			return nil, err
		}
		// A cancelled or expired request must not be retried: the caller has given up.
		// Joining the context error keeps a hit deadline visible behind the transport error.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.Join(err, ctxErr)
		}

		tflog.Warn(ctx, "retrying read-only request after transport error", map[string]interface{}{
			"method":  req.Method,
			"url":     req.URL.Redacted(),
			"attempt": attempt,
			"error":   err.Error(),
		})

		if waitErr := sleepWithContext(ctx, withJitter(delay)); waitErr != nil {
			return nil, errors.Join(err, waitErr)
		}
		delay *= 2

		// Cloned only after the wait, so a body opened by GetBody is always sent, and so
		// closed by the transport, rather than dropped when the context ends mid-wait.
		retryReq, cloneErr := cloneForRetry(req)
		if cloneErr != nil {
			// The body could not be reopened, so report the original failure.
			return nil, err
		}

		resp, err = base.RoundTrip(retryReq)
	}

	return resp, err
}

// isRetryableTransportError reports whether a new attempt could succeed where err failed.
// It rejects failures that come from the request or the environment rather than from a
// lost connection, so they fail at once instead of after every retry. The list follows
// what hashicorp/go-retryablehttp treats as permanent; redirects are not checked because
// a RoundTripper never follows them.
func isRetryableTransportError(err error) bool {
	// TLS certificate failures, for example a proxy re-signing traffic with a CA this
	// machine does not trust.
	var certErr *tls.CertificateVerificationError
	var unknownAuthorityErr x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidCertErr x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &unknownAuthorityErr) ||
		errors.As(err, &hostnameErr) || errors.As(err, &invalidCertErr) {
		return false
	}

	// net/http reports these with no exported type, so the message is all there is.
	msg := err.Error()
	for _, permanent := range []string{
		"unsupported protocol scheme",
		"invalid header",
		"certificate is not trusted", // macOS reports untrusted certificates this way
	} {
		if strings.Contains(msg, permanent) {
			return false
		}
	}

	return true
}

// withJitter returns a wait between half of d and d. A dropped connection fails every
// request in flight on it at once, and without jitter they would all retry together.
func withJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	half := d / 2
	return half + rand.N(d-half+1)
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
	if !canReplayBody(req) {
		return nil, errBodyNotReplayable
	}

	clone := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return clone, nil
	}

	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	clone.Body = body

	return clone, nil
}

// canReplayBody reports whether req can be sent again: it has no body, or a GetBody that
// opens a fresh copy of it.
func canReplayBody(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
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
