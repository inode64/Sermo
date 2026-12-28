// Package httpx owns Sermo's HTTP clients (NewClient, NewProbeClient), the
// request helpers Do, ErrorBody and SuccessStatus, and the shared header and
// media-type names.
package httpx

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// HeaderAccept is the standard Accept request header.
	HeaderAccept = "Accept"
	// HeaderAuthorization is the standard Authorization request header.
	HeaderAuthorization = "Authorization"
	// HeaderContentType is the standard Content-Type header.
	HeaderContentType = "Content-Type"
	// HeaderServer is the standard Server response header.
	HeaderServer = "Server"
)

const (
	// ContentTypeJSON is the JSON media type used by Sermo HTTP clients and APIs.
	ContentTypeJSON = "application/json"
)

const (
	statusClassDivisor = 100
	statusClassSuccess = 2
	// ErrorBodyLimit bounds a non-2xx response body captured into an error.
	ErrorBodyLimit = 256
)

// SuccessStatus reports whether code is a 2xx HTTP status.
func SuccessStatus(code int) bool {
	return code/statusClassDivisor == statusClassSuccess
}

// ErrorBody reads at most limit bytes of resp's body, trimmed. Callers use it
// after a non-success status so the operator sees the remote error text.
func ErrorBody(resp *http.Response, limit int64) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return strings.TrimSpace(string(snippet))
}

// errNilResponse reports a transport that broke net/http's contract by
// returning neither a response nor an error.
var errNilResponse = errors.New("http: nil response without error")

// Doer performs an HTTP request; *http.Client satisfies it. Callers take the
// interface so tests can inject a stub.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Do performs req through client and guarantees a non-nil response whenever it
// returns a nil error. net/http already documents that contract ("On error, any
// Response can be ignored"), but it is not expressible in the type system, so
// every caller would otherwise repeat the same defensive check — or, as static
// analysis keeps pointing out, skip it. The transport error is returned
// unchanged so each caller keeps its own wrapping and credential scrubbing.
func Do(client Doer, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	switch {
	case err != nil:
		//nolint:wrapcheck // by design, see above: the caller wraps, and the notify/telegram callers must scrub the bot token out of the *url.Error first.
		return nil, err
	case resp == nil:
		return nil, errNilResponse
	}
	return resp, nil
}

// cloneDefaultTransport returns a mutable copy of the process default HTTP
// transport. A caller may replace http.DefaultTransport with a custom
// RoundTripper; use a working zero-value transport rather than panic when the
// caller needs Transport-specific settings such as a dialer or TLS config.
func cloneDefaultTransport() *http.Transport {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		return transport.Clone()
	}
	return &http.Transport{}
}

// DialFunc dials one connection for an HTTP transport; conn.BindDialContext
// provides the interface-bound form.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// ClientOptions selects what a Sermo HTTP client needs beyond the default
// transport. The zero value asks for a plain client on the shared default
// transport.
type ClientOptions struct {
	// Timeout bounds the whole exchange; zero relies on the request context.
	Timeout time.Duration
	// DialContext replaces the transport dialer (an interface-bound dialer).
	DialContext DialFunc
	// TLS replaces the transport's TLS client configuration.
	TLS *tls.Config
	// Proxy replaces the environment proxy selection.
	Proxy func(*http.Request) (*url.URL, error)
	// DisableKeepAlives closes each connection after its exchange, for probes
	// that must not leave sockets open on the target.
	DisableKeepAlives bool
	// NoRedirects returns a redirect as the response instead of following it.
	// A delivery client needs it: Go replays a 301/302/303 POST as a bodyless
	// GET and sends the old URL as Referer and custom headers to the new host,
	// so a 2xx there would report a message that was never posted.
	NoRedirects bool
}

// NewClient is the single constructor for Sermo's HTTP clients. Options that
// touch the transport get their own clone of the default transport; a client
// that only sets a timeout shares the default transport and its pool.
func NewClient(opts ClientOptions) *http.Client {
	client := &http.Client{Timeout: opts.Timeout}
	if opts.NoRedirects {
		client = WithoutRedirects(client)
	}
	if opts.DialContext == nil && opts.TLS == nil && opts.Proxy == nil && !opts.DisableKeepAlives {
		return client
	}
	tr := cloneDefaultTransport()
	if opts.DialContext != nil {
		tr.DialContext = opts.DialContext
	}
	if opts.TLS != nil {
		tr.TLSClientConfig = opts.TLS
	}
	if opts.Proxy != nil {
		tr.Proxy = opts.Proxy
	}
	tr.DisableKeepAlives = opts.DisableKeepAlives
	client.Transport = tr
	return client
}

// WithoutRedirects returns a copy of client that hands back a redirect as the
// response instead of following it. The copy leaves a shared client as it was.
func WithoutRedirects(client *http.Client) *http.Client {
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copied
}

// NewProbeClient builds the client every health probe must use: it never keeps
// a connection between exchanges. A probe exists to observe the target's accept
// path on each cycle; a pooled connection opened before the target stopped
// accepting keeps answering on the socket it already owns and hides the outage
// (a collector that exhausted its file descriptors answered "ready" for hours
// over such a connection while every new client timed out).
//
// It also never uses the HTTP(S)_PROXY environment: a probe through an
// ambient proxy would measure the proxy, and the egress interface would bind
// the proxy connection instead of the target's. Only an explicit opts.Proxy
// (the http check's `proxy:`) routes a probe through a proxy.
func NewProbeClient(opts ClientOptions) *http.Client {
	opts.DisableKeepAlives = true
	client := NewClient(opts)
	if tr, ok := client.Transport.(*http.Transport); ok && opts.Proxy == nil {
		tr.Proxy = nil
	}
	return client
}
