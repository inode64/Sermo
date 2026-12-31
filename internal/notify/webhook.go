package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/httpx"
	"sermo/internal/netutil"
)

// webhookTimeout bounds a webhook POST so a slow endpoint cannot stall a watch
// cycle.
const webhookTimeout = 15 * time.Second

const (
	pushPayloadTitleKey   = "title"
	pushPayloadMessageKey = "message"
)

// Webhook URL prefix constants are the supported webhook transport URL schemes.
const (
	webhookURLPrefixHTTP  = netutil.URLSchemeHTTP + netutil.URLSchemeSeparator
	webhookURLPrefixHTTPS = netutil.URLSchemeHTTPS + netutil.URLSchemeSeparator
)

// webhookPoster delivers a JSON payload to a webhook; injected so tests do not
// hit the network. label names the transport in error messages; headers are
// optional extra request headers (e.g. an Authorization token).
type webhookPoster func(ctx context.Context, label, webhook string, headers map[string]string, payload []byte) error

func webhookPayload(v any) []byte {
	b, _ := json.Marshal(v) //nolint:errchkjson // callers pass maps of plain strings, which cannot fail to encode
	return b
}

// pushMessageFields renders the title/message fields shared by Gotify and
// ntfy. A subject-only notification travels as the message without a title.
func pushMessageFields(msg Message) map[string]any {
	fields := map[string]any{pushPayloadMessageKey: msg.Subject}
	if msg.Body != "" {
		fields[pushPayloadTitleKey] = msg.Subject
		fields[pushPayloadMessageKey] = msg.Body
	}
	return fields
}

func sendWebhook(ctx context.Context, post webhookPoster, label, webhook string, headers map[string]string, payload []byte) error {
	if post == nil {
		post = postWebhook
	}
	return post(ctx, label, webhook, headers, payload)
}

// webhookNotifier is the shared shape of the webhook-posting notifiers: a named
// webhook plus the payload renderer that gives each service its body format.
// Uses only net/http (no external dependency).
type webhookNotifier struct {
	name    string
	typ     string
	webhook string
	headers map[string]string // optional extra request headers (auth tokens)
	post    webhookPoster
	payload func(Message) []byte
	// escape makes plain text literal under the service's markup; nil when
	// the service receives plain text.
	escape func(string) string
}

// Name returns the notifier's configured name.
func (n *webhookNotifier) Name() string { return n.name }

// Type returns the notifier type identifier.
func (n *webhookNotifier) Type() string { return n.typ }

func (n *webhookNotifier) escapeMarkup() func(string) string { return n.escape }

// Send posts the rendered message to the configured webhook. Sermo's own
// subjects and bodies are plain text; they are escaped here unless a template
// already produced markup from escaped values.
func (n *webhookNotifier) Send(ctx context.Context, msg Message) error {
	if n.escape != nil && msg.raw == nil {
		msg = escapedForMarkup(msg, n.escape)
	}
	return sendWebhook(ctx, n.post, n.typ, n.webhook, n.headers, n.payload(msg))
}

// webhookTransport is for incoming webhooks that use the configured URL
// verbatim and differ only in their message format.
func webhookTransport(payload func(Message) []byte) transport {
	return transport{
		validate: validateWebhookConfig,
		build: func(name string, entry map[string]any) (Notifier, error) {
			return &webhookNotifier{
				name: name, typ: cfgval.String(entry[KeyType]), webhook: webhookURL(entry), payload: payload,
			}, nil
		},
	}
}

// postWebhook POSTs a JSON payload and fails on a non-2xx answer; label names
// the transport in error messages.
func postWebhook(ctx context.Context, label, webhook string, headers map[string]string, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(payload))
	if err != nil {
		// url.Parse also returns a *url.Error embedding the raw URL (reachable
		// when a token carries a control char), so scrub this path too.
		return fmt.Errorf("build %s webhook request: %w", label, netutil.URLErrorCause(err))
	}
	req.Header.Set(httpx.HeaderContentType, httpx.ContentTypeJSON)
	for name, value := range headers {
		req.Header.Set(name, value)
	}

	client := httpx.NewClient(httpx.ClientOptions{Timeout: webhookTimeout, NoRedirects: true})
	resp, err := httpx.Do(client, req)
	if err != nil {
		// A transport error is a *url.Error whose text embeds the full request
		// URL; for Telegram that URL carries the bot token, and this error is
		// surfaced in notify-failed events and the web UI. Report only the
		// underlying cause so no credential ever reaches an event or log.
		// A transport failure (a lookup that timed out, a refused or reset
		// connection) may succeed a moment later.
		return Temporary(fmt.Errorf("post %s webhook: %w", label, netutil.URLErrorCause(err)))
	}
	defer func() { _ = resp.Body.Close() }()

	if !httpx.SuccessStatus(resp.StatusCode) {
		err := fmt.Errorf("%s webhook returned %s: %s", label, resp.Status, httpx.ErrorBody(resp, httpx.ErrorBodyLimit))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
			return Temporary(err)
		}
		return err
	}
	return nil
}

// Validation errors reach logs and the dashboard. A URL parser error can
// include credentials from the configured webhook.
func parseWebhookURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	httpScheme := strings.HasPrefix(raw, webhookURLPrefixHTTP) || strings.HasPrefix(raw, webhookURLPrefixHTTPS)
	if err != nil || u.Hostname() == "" || !httpScheme {
		return nil, errors.New("must be an http(s) URL")
	}
	if port := u.Port(); port != "" {
		if n, ok := cfgval.Int(port); !ok || !cfgval.ValidTCPPort(n) {
			return nil, fmt.Errorf("port must be in %s", cfgval.TCPPortRange())
		}
	}
	return u, nil
}

// Push endpoints change only the last segment. JoinPath would also clean
// the proxy prefix. Both callers use EscapedPath and literal separators,
// so every percent escape in the replacement path is complete.
func pushEndpoint(u *url.URL, escapedPath string) string {
	u.RawPath, u.Fragment = escapedPath, ""
	u.Path, _ = url.PathUnescape(escapedPath)
	return u.String()
}

// webhookURL reads the webhook for an enabled notifier entry.
func webhookURL(entry map[string]any) string { return cfgval.String(entry[KeyWebhook]) }
