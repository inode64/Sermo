package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sermo/internal/checks"
	"sermo/internal/hostfs"
	"sermo/internal/operation"
	"slices"
	"strings"

	"sermo/internal/config"
	"sermo/internal/httpx"
	"sermo/internal/netutil"
	"sermo/internal/web"
)

// daemonWebDo is the transport owner for requests from sermoctl to sermod's web
// API. It resolves the endpoint, builds and authenticates the request, attaches
// mutation headers, and performs the bounded exchange. The caller owns the
// response body.
func (a App) daemonWebDo(ctx context.Context, cfg *config.Config, method, what string, csrf bool, buildURL func(base string) string) (*http.Response, error) {
	base, err := webAPIBase(cfg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, buildURL(base), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build %s request: %w", what, err)
	}
	if csrf {
		req.Header.Set(web.HeaderCSRF, web.CSRFHeaderValue)
		// A mutation must name the generation it was aimed at, so a reload cannot
		// swap the target's identity underneath it. Read it first: without the
		// header the daemon answers 428 and the mutation never runs.
		if generation := a.daemonWebGeneration(ctx, cfg); generation != "" {
			req.Header.Set(web.HeaderGeneration, generation)
		}
	}
	// If the config declares an admin password, send Basic auth (any user + pw).
	a.applyDaemonWebAuth(req, cfg)

	resp, err := httpx.Do(daemonWebClient(ctx), req)
	if err != nil {
		return nil, fmt.Errorf("talking to daemon web UI: %w (is sermod running with web.port set?)", err)
	}
	return resp, nil
}

// postDaemonAction sends one admin action to the daemon and decodes its
// outcome with the HTTP status. sermod answers 200 for a completed action and
// 409 for a refused or incomplete one, both carrying an ActionResult, so both
// return it without an error; any other status (auth, stale generation, a
// proxy) is an error that names it, decoded body or not.
func (a App) postDaemonAction(ctx context.Context, cfg *config.Config, what, path string) (web.ActionResult, int, error) {
	resp, err := a.daemonWebDo(ctx, cfg, http.MethodPost, what, true, func(base string) string {
		return base + path
	})
	if err != nil {
		return web.ActionResult{}, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	var result web.ActionResult
	decodeErr := json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict {
		if decodeErr != nil {
			return web.ActionResult{}, resp.StatusCode, fmt.Errorf("decode %s response: %w", what, decodeErr)
		}
		return result, resp.StatusCode, nil
	}
	message := strings.TrimSpace(result.Message)
	if message == "" {
		message = resp.Status
	}
	return result, resp.StatusCode, fmt.Errorf("%s failed (%d): %s%s", what, resp.StatusCode, message, daemonWebStatusHint(resp.StatusCode))
}

// A manual close refused by the daemon has the same exit code as an operation
// blocked by a guard, lock or changed process identity.
func daemonActionExit(result web.ActionResult, status int) int {
	switch {
	case result.OK:
		return exitSuccess
	case status == http.StatusConflict:
		return exitBlocked
	default:
		return exitRuntimeError
	}
}

// daemonWebClient builds the client of one request to the daemon. The caller's
// deadline governs a request that waits for daemon work, however long; the web
// client bound only covers a request without one. The request carries the
// daemon's runtime token, so it never takes the HTTP(S)_PROXY environment: a
// proxy would receive that admin credential.
func daemonWebClient(ctx context.Context) *http.Client {
	return httpx.NewProbeClient(httpx.ClientOptions{Timeout: netutil.TimeoutFromContext(ctx, daemonWebClientTimeout)})
}

// daemonWebGeneration reads the daemon's current backend generation, which every
// response carries. An empty answer means the daemon is not tracking generations
// (or could not be reached), and the caller sends no header — which is exactly
// what the daemon expects in that case.
func (a App) daemonWebGeneration(ctx context.Context, cfg *config.Config) string {
	// csrf=false is the recursion boundary: generation lookup uses the shared
	// transport but never asks for another generation lookup itself.
	// The GET route also accepts HEAD: obtain its generation without transferring
	// the watch inventory. The server still constructs that snapshot.
	resp, err := a.daemonWebDo(ctx, cfg, http.MethodHead, "daemon generation", false, func(base string) string {
		return base + web.APIPathWatches
	})
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	return strings.TrimSpace(resp.Header.Get(web.HeaderGeneration))
}

func (a App) applyDaemonWebAuth(req *http.Request, cfg *config.Config) {
	if pw := a.daemonWebPassword(cfg); pw != "" {
		// The daemon accepts any user name; the password is the credential.
		req.SetBasicAuth(daemonWebAuthUser, pw)
	}
}

// daemonWebPassword resolves the credential sermoctl sends to the daemon web
// API, in order of precedence:
//
//  1. $SERMO_WEB_PASSWORD — an explicit operator choice, and the only option
//     when the daemon is not on this host.
//  2. <engine.runtime>/web.token — the daemon's own runtime token, but only for a
//     daemon on this host (see daemonIsLocal): the token of a local sermod means
//     nothing to a remote one. It is what makes hashed credentials usable, since a hash cannot be
//     turned back into the password the API expects.
//
// An empty result means no credential was found. The request is still sent: the
// dashboard may have no authentication at all, and a 401 is reported by the
// caller with the guidance in daemonWebAuthHint.
func (a App) daemonWebPassword(cfg *config.Config) string {
	if pw := strings.TrimSpace(a.Env(config.EnvWebPassword)); pw != "" {
		return pw
	}
	if a.daemonIsLocal(cfg) {
		if token := readDaemonWebToken(cfg.Global.RuntimeDir()); token != "" {
			return token
		}
	}
	return ""
}

// daemonIsLocal reports whether web.address names this host. A runtime token is
// only a credential for the daemon that wrote it, so sending it to a remote
// sermod would replace a working password with a guaranteed 401.
func (a App) daemonIsLocal(cfg *config.Config) bool {
	bind, err := cfg.Global.WebBind()
	if err != nil {
		return false
	}
	addr := bind.Host
	if netutil.IsLocalhostName(addr) {
		return true
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		return false
	}
	// A wildcard bind (0.0.0.0, ::) is reached over loopback from this host.
	return ip.IsLoopback() || ip.IsUnspecified() || a.hostHasAddress(ip)
}

// hostHasAddress reports whether ip is assigned to an interface of this host,
// where a daemon bound to it listens. web.address is a bind address, but a config
// copied from another machine can name that machine; an address list that cannot
// be read proves nothing, so the token stays home.
func (a App) hostHasAddress(ip net.IP) bool {
	list := a.interfaceAddrs
	if list == nil {
		list = net.InterfaceAddrs
	}
	addrs, err := list()
	if err != nil {
		return false
	}
	return slices.ContainsFunc(addrs, func(addr net.Addr) bool {
		assigned, ok := addr.(*net.IPNet)
		return ok && assigned.IP.Equal(ip)
	})
}

// daemonWebAuthHint tells the operator how to supply a credential when the
// daemon refuses the request. Hashed credentials cannot be sent as a password,
// so the runtime token or SERMO_WEB_PASSWORD is the way in.
const daemonWebAuthHint = " — run as the daemon user so " + config.DaemonWebTokenFilename +
	" under engine.runtime is readable, or set " + config.EnvWebPassword

// daemonWebStatusHint appends the credential hint to a refused request, and
// nothing to any other failure.
func daemonWebStatusHint(status int) string {
	if status == http.StatusUnauthorized {
		return daemonWebAuthHint
	}
	return ""
}

// readDaemonWebToken reads the daemon's runtime token, or "" when it is absent
// or unreadable (sermoctl running as another user).
func readDaemonWebToken(runtimeDir string) string {
	data, err := hostfs.ReadFile(filepath.Join(runtimeDir, config.DaemonWebTokenFilename))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// daemonAPIJSONWithConfig performs best-effort enrichment using the command's
// configuration. Missing configuration, transport or decoding failures are silent.
func (a App) daemonAPIJSONWithConfig(ctx context.Context, cfg *config.Config, path string, out any) bool {
	return cfg != nil && a.daemonAPIRead(ctx, cfg, path, out) == nil
}

// daemonAPIRead decodes the daemon's answer to one GET into out. The commands
// whose whole output is that answer use it, because it says why there is none.
func (a App) daemonAPIRead(ctx context.Context, cfg *config.Config, path string, out any) error {
	body, status, err := a.daemonAPIGetWithConfig(ctx, cfg, path)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("daemon answered %d %s%s", status, strings.TrimSpace(string(body)), daemonWebStatusHint(status))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode daemon API response for %s: %w", path, err)
	}
	return nil
}

func (a App) daemonAPIGetWithConfig(ctx context.Context, cfg *config.Config, path string) ([]byte, int, error) {
	resp, err := a.daemonWebDo(ctx, cfg, http.MethodGet, "daemon API", false, func(base string) string {
		return base + path
	})
	if err != nil {
		return nil, 0, fmt.Errorf("daemon API GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read daemon API response for %s: %w", path, err)
	}
	return body, resp.StatusCode, nil
}

// DaemonServiceState is the daemon's computed view of one service: its state,
// the reason behind a degraded one and each check that does not pass, worded
// as an operation's event words it.
type DaemonServiceState struct {
	State  string
	Reason string
	// PendingSince and HeldBy qualify a pending restart: when the files the
	// service still runs were replaced, and the guard that holds the restart.
	PendingSince string
	HeldBy       string
	Failing      []string
}

func (a App) fetchDaemonServiceStateWithConfig(ctx context.Context, cfg *config.Config, service string) (DaemonServiceState, bool) {
	var detail struct {
		State               string      `json:"state"`
		StateReason         string      `json:"state_reason"`
		RestartPendingSince string      `json:"restart_pending_since"`
		RestartHeldBy       string      `json:"restart_held_by"`
		Checks              []web.Check `json:"checks"`
	}
	if !a.daemonAPIJSONWithConfig(ctx, cfg, web.APIPathServices+"/"+url.PathEscape(service), &detail) || detail.State == "" {
		return DaemonServiceState{}, false
	}
	view := DaemonServiceState{State: detail.State, Reason: detail.StateReason, PendingSince: detail.RestartPendingSince, HeldBy: detail.RestartHeldBy}
	for _, c := range detail.Checks {
		// Between runs a slower check still contributes to service health.
		// The daemon keeps its timestamp even after marking it stale.
		if c.Stale || (!c.Ran && c.At == "") || c.Skipped || c.OK || checks.VerdictlessMode(c.Reports) {
			continue
		}
		view.Failing = append(view.Failing, operation.FailedCheckText(checks.Result{Check: c.Name, Optional: c.Optional, Message: c.Message}))
	}
	return view, true
}

func (a App) fetchDaemonWatchDetail(ctx context.Context, cfg *config.Config, watch string) (web.Watch, bool) {
	var watches []web.Watch
	if !a.daemonAPIJSONWithConfig(ctx, cfg, web.APIPathWatches, &watches) {
		return web.Watch{}, false
	}
	for i := range watches {
		if watches[i].Name == watch {
			return watches[i], true
		}
	}
	return web.Watch{}, false
}

// fetchDaemonServices returns the daemon's computed view of its configured
// services by name, or nil when sermod or its web API does not answer.
func (a App) fetchDaemonServices(ctx context.Context, cfg *config.Config) map[string]web.Service {
	var services []web.Service
	if !a.daemonAPIJSONWithConfig(ctx, cfg, web.APIPathServices, &services) {
		return nil
	}
	out := make(map[string]web.Service, len(services))
	for i := range services {
		if s := &services[i]; s.Name != "" && s.State != "" {
			out[s.Name] = *s
		}
	}
	return out
}

func (a App) fetchDaemonApplicationStates(ctx context.Context, cfg *config.Config) map[string]string {
	var apps []struct {
		Name  string `json:"name"`
		State string `json:"state"`
	}
	if !a.daemonAPIJSONWithConfig(ctx, cfg, web.APIPathApplications, &apps) {
		return nil
	}
	out := make(map[string]string, len(apps))
	for _, application := range apps {
		if application.Name != "" && application.State != "" {
			out[application.Name] = application.State
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func webAPIBase(cfg *config.Config) (string, error) {
	bind, err := cfg.Global.WebBind()
	if err != nil {
		switch {
		case errors.Is(err, config.ErrWebNotConfigured):
			return "", errors.New("web UI is not enabled in config (no web: block or no port); the event API is exposed by the running daemon")
		case errors.Is(err, config.ErrWebPortUnset):
			return "", errors.New("web.port is not set in config")
		default:
			// WebBind already returns an operator-facing message; wrapcheck
			// still requires wrapping the external error, so the wrap is identity.
			return "", fmt.Errorf("%w", err) // nosemgrep: error-wrap-must-add-context
		}
	}
	return daemonWebSchemeHTTP + netutil.URLSchemeSeparator + netutil.JoinHostPort(daemonDialHost(bind.Host), bind.Port), nil
}

// daemonDialHost is the host sermoctl dials for a listener bound to host. A
// wildcard names no peer, and this host's loopback is always among the addresses
// it serves.
func daemonDialHost(host string) string {
	ip := net.ParseIP(host)
	switch {
	case ip == nil || !ip.IsUnspecified():
		return host
	case ip.To4() != nil:
		return netutil.LoopbackIPv4
	default:
		return net.IPv6loopback.String()
	}
}
