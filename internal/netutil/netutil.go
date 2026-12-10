// Package netutil provides shared network helpers and transport policy.
package netutil

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// redactedMark replaces any credential material in a redacted URL.
const redactedMark = "xxxxx"

// userinfoUsernameStop are the bytes a URL username cannot contain; a ':' seen
// after one of them belongs to a host port, path or query, not to userinfo.
const userinfoUsernameStop = "/?#@"

// RedactURL strips credential material from a URL so it is safe to put in an
// error, event or log. It masks the userinfo password and drops the entire
// query string — `?token=` / `?access_token=` are common credential carriers
// Go never redacts. The password is masked textually before any parsing: an
// unencoded '/', '?', '#' or '@' inside it makes url.Parse fail or read part
// of it as a port, path or query, and neither may surface the credential.
func RedactURL(raw string) string {
	raw = redactUserinfoPassword(raw)
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i]
	}
	if u, err := url.Parse(raw); err == nil {
		if u.User != nil {
			if _, hasPassword := u.User.Password(); hasPassword {
				u.User = url.UserPassword(u.User.Username(), redactedMark)
			}
		}
		return u.String()
	}
	return raw
}

// redactUserinfoPassword masks everything from the first ':' of the userinfo
// up to the last '@' of the URL, so a password containing any delimiter is
// covered entirely. It may over-redact a URL that has both a host port and an
// '@' in its path; for a log or error message that is the safe direction.
func redactUserinfoPassword(raw string) string {
	start := strings.Index(raw, "//")
	if start < 0 {
		return raw
	}
	start += len("//")
	userinfo, hostPath, ok := strings.CutLast(raw[start:], "@")
	if !ok {
		return raw
	}
	colon := strings.IndexByte(userinfo, ':')
	if colon < 0 || strings.ContainsAny(userinfo[:colon], userinfoUsernameStop) {
		return raw
	}
	return raw[:start] + userinfo[:colon+1] + redactedMark + "@" + hostPath
}

// URLErrorCause unwraps a *url.Error to its underlying cause, dropping the URL
// text it embeds (which may carry a credential). Callers that still want to
// show the URL should pass it separately through RedactURL.
func URLErrorCause(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

const (
	// LoopbackIPv4 is the IPv4 loopback address used for local-only defaults.
	LoopbackIPv4 = "127.0.0.1"
	// Localhost is the host name every resolver maps to the loopback address.
	Localhost = "localhost"
	// NetworkUnix is the net package network name for Unix-domain sockets.
	NetworkUnix = "unix"
)

// IsLocalhostName reports whether host is localhost or a name under it, the
// names RFC 6761 reserves for loopback.
func IsLocalhostName(host string) bool {
	return host == Localhost || strings.HasSuffix(host, "."+Localhost)
}

// URL scheme constants shared by packages that must not depend on each other.
const (
	URLSchemeHTTP      = "http"
	URLSchemeHTTPS     = "https"
	URLSchemeSeparator = "://"
)

// JoinHostPort formats host with an integer port using net.JoinHostPort rules.
func JoinHostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// TimeoutFromContext derives a dial timeout from ctx's deadline: the remaining
// time when one is set, fallback when there is none, and 1ns when the deadline
// has already passed so the dial fails fast instead of hanging.
func TimeoutFromContext(ctx context.Context, fallback time.Duration) time.Duration {
	dl, ok := ctx.Deadline()
	if !ok {
		return fallback
	}
	if d := time.Until(dl); d > 0 {
		return d
	}
	return time.Nanosecond
}

// TLSClientConfig returns a fresh TLS client configuration for host with SNI
// set and TLS 1.2 as the minimum version. Certificate verification is on.
// Callers that accept a friendly tls mode should use TLSClientConfigForMode.
func TLSClientConfig(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

// TLSClientConfigForMode returns a fresh TLS client configuration for host.
// TLSModeSkipVerify (and its friendly spellings) sets InsecureSkipVerify;
// every other mode, including empty and TLSModeTrue, is verified TLS.
// Callers that want plaintext must not call this: an empty mode is not
// "disable TLS".
func TLSClientConfigForMode(host, mode string) *tls.Config {
	tc := TLSClientConfig(host)
	if NormalizeTLS(mode) == TLSModeSkipVerify {
		tc.InsecureSkipVerify = true //nolint:gosec // G402: reached only when the operator configured tls: skip-verify; every other mode verifies.
	}
	return tc
}

// TLS mode tokens shared by the transports that accept a friendly tls value.
const (
	TLSModeTrue       = "true"
	TLSModeSkipVerify = "skip-verify"
)

// NormalizeTLS maps a friendly tls value to the canonical mode: "" plaintext,
// "true" verified TLS, "skip-verify" unverified TLS, or a custom name passed
// through (e.g. a registered go-sql-driver tls config). Shared by the conn
// probes and the Docker HTTP transport, which accept the same spellings.
func NormalizeTLS(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "false", "no", "off":
		return ""
	case TLSModeTrue, "yes", "on", "required":
		return TLSModeTrue
	case TLSModeSkipVerify:
		return TLSModeSkipVerify
	default:
		return s
	}
}

// ValidTLSValue reports whether s is one of the shared friendly tls spellings
// every transport accepts (the boolean forms plus required and skip-verify).
// Transports with extra modes (e.g. the SQL drivers' sslmode names) extend it
// on their side, so a common spelling can never be accepted by one transport
// and rejected by another.
func ValidTLSValue(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case TLSModeTrue, "false", "yes", "no", "on", "off", "required", TLSModeSkipVerify:
		return true
	default:
		return false
	}
}
