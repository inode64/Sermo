package conn

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	ldap "github.com/go-ldap/ldap/v3"

	"sermo/internal/netutil"
)

const (
	defaultLDAPProbeTimeout = 5 * time.Second
	ldapBindAnonymous       = "anonymous"
	ldapBindSimple          = "simple"
	ldapResultSuccess       = "success"
)

// ldapProtocol probes an LDAP directory using go-ldap. With no user it performs
// an anonymous bind; with a user/password it performs a simple bind (the user is
// the bind DN). TLS is implicit (LDAPS) when enabled — use port 636.
type ldapProtocol struct{}

func (ldapProtocol) Name() string       { return ProtocolNameLDAP }
func (ldapProtocol) DefaultPort() int   { return defaultPortLDAP }
func (ldapProtocol) RequiresUser() bool { return false }

// Probe returns at the context deadline: go-ldap is not context-aware, so the
// exchange runs under probeWithDeadline and each phase gets only the time left.
func (ldapProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	return probeWithDeadline(ctx, func(ctx context.Context) (Result, error) {
		return ldapProbe(ctx, cfg)
	})
}

func ldapProbe(ctx context.Context, cfg Config) (Result, error) {
	target := newProbeTarget(cfg, defaultPortLDAP)
	host, port := target.hostPort()
	timeout := netutil.TimeoutFromContext(ctx, defaultLDAPProbeTimeout)

	dialURL, useTLS := buildLDAPURL(host, port, cfg.TLS)
	opts := []ldap.DialOpt{ldap.DialWithDialer(target.dialerWithTimeout(timeout))}
	if useTLS {
		opts = append(opts, ldap.DialWithTLSConfig(netutil.TLSClientConfigForMode(host, cfg.TLS)))
	}

	l, err := ldap.DialURL(dialURL, opts...)
	if err != nil {
		return Result{}, probeErr(ProtocolNameLDAP, stepDial, err)
	}
	defer func() { _ = l.Close() }()
	// The dial (and LDAPS handshake) already spent part of the budget; reusing
	// the full timeout for the bind could double the probe's duration.
	l.SetTimeout(netutil.TimeoutFromContext(ctx, timeout))

	requireAuth := cfg.User != ""
	mode := ldapBindAnonymous
	var bindErr error
	if requireAuth {
		mode = ldapBindSimple
		bindErr = l.Bind(cfg.User, cfg.Password)
	} else {
		_, bindErr = l.SimpleBind(&ldap.SimpleBindRequest{AllowEmptyPassword: true})
	}

	// busy(51) and unavailable(52) are the directory saying it cannot serve
	// now: neither a healthy anonymous answer nor a crash.
	if lerr, ok := errors.AsType[*ldap.Error](bindErr); ok &&
		(lerr.ResultCode == ldap.LDAPResultBusy || lerr.ResultCode == ldap.LDAPResultUnavailable) {
		return busyResult(Result{Extra: map[string]string{extraBind: mode}},
			Busy{Code: strconv.Itoa(int(lerr.ResultCode)), Reason: lerr.Error()}), nil
	}

	bindOK := bindErr == nil
	serverResponded := bindOK
	if !bindOK {
		if lerr, ok := errors.AsType[*ldap.Error](bindErr); ok && lerr.ResultCode != ldap.ErrorNetwork {
			serverResponded = true // the server replied with an LDAP result code
		}
	}
	if !ldapSucceeds(bindOK, serverResponded, requireAuth) {
		return Result{}, fmt.Errorf("ldap bind: %w", bindErr)
	}

	extra := map[string]string{extraBind: mode}
	if bindErr != nil {
		extra[extraResult] = bindErr.Error() // anonymous: server up but bind rejected
	} else {
		extra[extraResult] = ldapResultSuccess
	}
	return Result{Extra: extra}, nil
}

// buildLDAPURL builds the dial URL and reports whether TLS (LDAPS) is used.
func buildLDAPURL(host string, port int, tlsMode string) (dialURL string, useTLS bool) {
	useTLS = netutil.NormalizeTLS(tlsMode) != ""
	scheme := "ldap"
	if useTLS {
		scheme = "ldaps"
	}
	// Built as a URL, not concatenated: an IPv6 zone's % must be escaped for
	// go-ldap to parse it.
	target := url.URL{Scheme: scheme, Host: netutil.JoinHostPort(host, port)}
	return target.String(), useTLS
}

// ldapSucceeds decides the outcome: an anonymous check passes if the server
// responded at all (a successful bind or an LDAP-level rejection — both prove it
// is up and speaking LDAP, only a transport error fails); a credentialed check
// requires the bind to succeed.
func ldapSucceeds(bindOK, serverResponded, requireAuth bool) bool {
	if requireAuth {
		return bindOK
	}
	return serverResponded
}
