// Package web serves a small read-and-act dashboard for the daemon: it lists the
// monitored services with their status and lets an operator monitor/unmonitor and
// start/stop/restart/reload/pause/resume/repair them. It is deliberately minimal and depends on the daemon
// only through the Backend interface, so it stays decoupled and testable.
//
// Access is optional password auth with admin (read+act) and guest (read-only)
// roles: browsers log in on the /login form and carry a session cookie, API
// clients send HTTP Basic auth. State-changing POST requests also require an
// X-Sermo-Csrf header. When
// no passwords are configured the UI is open — bind to a trusted interface
// (loopback by default) or set passwords / front it with an authenticating reverse
// proxy. GET /livez and GET /readyz are always public for health probes.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sermo/internal/httpx"
	"sermo/internal/logfile"
	"sermo/internal/operation"
	"sermo/internal/rules"
)

//go:embed index.html login.html
var assets embed.FS

const (
	headerCacheControl          = "Cache-Control"
	headerContentSecurityPolicy = "Content-Security-Policy"
	headerContentType           = httpx.HeaderContentType
	headerReferrerPolicy        = "Referrer-Policy"
	headerSecFetchMode          = "Sec-Fetch-Mode"
	headerSecFetchSite          = "Sec-Fetch-Site"
	headerOrigin                = "Origin"
	headerLocation              = "Location"
	headerRetryAfter            = "Retry-After"
	headerXForwardedFor         = "X-Forwarded-For"
	headerXForwardedHost        = "X-Forwarded-Host"
	headerXForwardedProto       = "X-Forwarded-Proto"
	secFetchModeNavigate        = "navigate"
	contentTypeHTML             = "text/html"
	headerXContentTypeOptions   = "X-Content-Type-Options"
	headerXFrameOptions         = "X-Frame-Options"
	contentTypeHTMLUTF8         = "text/html; charset=utf-8"
	contentTypeJSON             = httpx.ContentTypeJSON
	contentTypeTextUTF8         = "text/plain; charset=utf-8"
	headerValueDeny             = "DENY"
	headerValueNoCache          = "no-cache"
	headerValueNoStore          = "no-store"
	headerValueNoReferrer       = "no-referrer"
	headerValueSameOrigin       = "same-origin"
	headerValueNoSniff          = "nosniff"
	cspNonceBytes               = 16
	assetIndexHTML              = "index.html"
	templateNoncePlaceholder    = "{{CSP_NONCE}}"
	templateVersionPlaceholder  = "{{VERSION}}"
)

const (
	cspSeparator                = "; "
	cspSourceSelf               = "'self'"
	cspSourceNone               = "'none'"
	cspSourceUnsafeInline       = "'unsafe-inline'"
	cspSourceData               = "data:"
	cspNonceSourceSuffix        = "'"
	cspDirectiveDefaultSrc      = "default-src " + cspSourceSelf
	cspDirectiveScriptSrcPrefix = "script-src " + cspSourceSelf + " 'nonce-"
	cspDirectiveStyleSrc        = "style-src " + cspSourceSelf + " " + cspSourceUnsafeInline
	cspDirectiveImgSrc          = "img-src " + cspSourceSelf + " " + cspSourceData
	cspDirectiveBaseURI         = "base-uri " + cspSourceNone
	cspDirectiveFormAction      = "form-action " + cspSourceSelf
	cspDirectiveFrameAncestors  = "frame-ancestors " + cspSourceNone
)

const (
	routePathRoot   = "/"
	routePathLivez  = "/livez"
	routePathReadyz = "/readyz"
	routePathLogin  = "/login"
	routePathLogout = "/logout"
	apiPathPrefix   = APIPathRoot + "/"
)

// API path segment names used by routing and access-log classification.
const (
	apiSegmentRoot             = "api"
	apiSegmentActivity         = "activity"
	apiSegmentBlockers         = "blockers"
	apiSegmentDashboard        = "dashboard"
	apiSegmentDaemon           = "daemon"
	apiSegmentEvents           = "events"
	apiSegmentHost             = "host"
	apiSegmentLocks            = "locks"
	apiSegmentMetrics          = "metrics"
	apiSegmentMonitoring       = "monitoring"
	apiSegmentMounts           = "mounts"
	apiSegmentNotifiers        = "notifiers"
	apiSegmentPanic            = "panic"
	apiSegmentPreflight        = "preflight"
	apiSegmentReload           = "reload"
	apiSegmentRuntime          = "runtime"
	apiSegmentServices         = "services"
	apiSegmentSessions         = "sessions"
	apiSegmentSMBSessions      = "smb-sessions"
	apiSegmentTerminalSessions = "terminal-sessions"
	apiSegmentSLA              = "sla"
	apiSegmentState            = "state"
	apiSegmentStream           = "stream"
	apiSegmentWatches          = "watches"
	apiSegmentWhoami           = "whoami"
)

// HTTP action names accepted by the dashboard API.
const (
	apiActionReload    = string(rules.ActionReload)
	apiActionResume    = string(rules.ActionResume)
	apiActionMonitor   = "monitor"
	apiActionUnmonitor = "unmonitor"
	// APIActionMute withholds a service's, watch's or notifier's notifications
	// for the APIQueryFor duration; APIActionUnmute ends the mute early.
	APIActionMute   = "mute"
	APIActionUnmute = "unmute"
	APIQueryFor     = "for"
	apiActionExpand = "expand"
	apiActionProbe  = "probe"
	// APIActionSilence acknowledges a watch alarm until its confirmed state changes.
	APIActionSilence          = "silence"
	APIQueryRevision          = "revision"
	apiActionPause            = "pause"
	apiActionReplicationStart = "replication-start"
	apiSegmentButton          = "button"
	apiParamButton            = "button"
	apiActionPanicOn          = "on"
	apiActionPanicOff         = "off"
	apiActionRelease          = "release"
	apiActionClear            = "clear"
	apiActionCompact          = "compact"
	apiActionAlert            = string(rules.ActionAlert)
	apiActionTest             = "test"
	apiActionClose            = "close"
	apiActionCloseEmpty       = "close-empty"

	queryBoolOne  = "1"
	queryBoolTrue = "true"
	queryBoolYes  = "yes"
	queryBoolOn   = "on"
)

const (
	apiErrorCheckQueryRequired       = "check query parameter is required"
	apiErrorMuteForRequired          = "mute requires a for query parameter with a duration such as 1h"
	apiErrorMetricQueryRequired      = "metric query parameter is required"
	apiErrorEncodeResponse           = "failed to encode response"
	apiErrorBackendUnavailable       = "web backend unavailable"
	apiErrorGenerationInvalid        = "invalid X-Sermo-Generation header"
	apiErrorGenerationMissing        = "X-Sermo-Generation header is required"
	apiErrorGenerationStale          = "configuration changed; refresh and try again"
	apiErrorPanicAction              = "panic action must be on or off"
	apiErrorReloadUnavailable        = "reload is not available for this daemon"
	apiErrorUnknownActionPrefix      = "unknown action "
	apiErrorUnknownApplication       = "unknown application"
	apiErrorUnknownMountActionPrefix = "unknown mount action "
	apiErrorUnknownService           = "unknown service"
	apiErrorUnknownServiceOrCheck    = "unknown service or check"
	apiErrorUnknownAvailWatch        = "unknown watch or watch without availability"
	apiErrorUnknownWatchMetric       = "unknown watch or metric it does not publish"
	apiErrorUnknownCheckBand         = "unknown target or state band it does not declare"
	apiMessageReloadRequested        = "reload requested"
)

// Managed login1 close is an optional safety mode on the ordinary session route.
const apiQueryManagedByLogind = "managed_by_logind"

// API route variables and query parameter names.
const (
	apiParamAction      = "action"
	apiParamName        = "name"
	apiParamPID         = "pid"
	apiParamService     = "service"
	apiQueryBeforeID    = "before_id"
	apiQueryCheck       = "check"
	apiQueryForce       = "force"
	apiQueryKind        = "kind"
	apiQueryKill        = "kill"
	apiQueryLazy        = "lazy"
	apiQueryMetric      = "metric"
	apiQueryNoCascade   = "no_cascade"
	apiQueryOnlyErrors  = "only_errors"
	apiQuerySince       = "since"
	apiQueryStatus      = "status"
	apiQueryTerminal    = "terminal"
	apiQueryUser        = "user"
	apiQueryMultiplexer = "multiplexer"
	apiQuerySession     = "session"
	apiQueryVerbose     = "verbose"
	apiQueryWatch       = "watch"
)

const (
	routeMethodGet  = http.MethodGet + " "
	routeMethodPost = http.MethodPost + " "
	routeVarAction  = "{" + apiParamAction + "}"
	routeVarName    = "{" + apiParamName + "}"
	routeVarService = "{" + apiParamService + "}"
)

const (
	apiPathActivity   = apiPathPrefix + apiSegmentActivity
	apiPathDashboard  = apiPathPrefix + apiSegmentDashboard
	apiPathDaemon     = apiPathPrefix + apiSegmentDaemon
	apiPathHost       = apiPathPrefix + apiSegmentHost
	apiPathLocks      = apiPathPrefix + apiSegmentLocks
	apiPathMonitoring = apiPathPrefix + apiSegmentMonitoring
	apiPathMounts     = apiPathPrefix + apiSegmentMounts
	apiPathNotifiers  = apiPathPrefix + apiSegmentNotifiers
	apiPathPanic      = apiPathPrefix + apiSegmentPanic
	apiPathReload     = apiPathPrefix + apiSegmentReload
	apiPathState      = apiPathPrefix + apiSegmentState
	apiPathStream     = apiPathPrefix + apiSegmentStream
	apiPathWhoami     = apiPathPrefix + apiSegmentWhoami
)

const (
	routeIndex                        = routeMethodGet + routePathRoot
	routeLoginForm                    = routeMethodGet + routePathLogin
	routeLoginSubmit                  = routeMethodPost + routePathLogin
	routeLogout                       = routeMethodPost + routePathLogout
	routeLivez                        = routeMethodGet + routePathLivez
	routeReadyz                       = routeMethodGet + routePathReadyz
	routeAPIWhoami                    = routeMethodGet + apiPathWhoami
	routeAPIServices                  = routeMethodGet + APIPathServices
	routeAPISessions                  = routeMethodGet + APIPathSessions
	routeAPIWatches                   = routeMethodGet + APIPathWatches
	routeAPIWatchesRefresh            = routeMethodPost + APIPathWatches + "/" + APISegmentRefresh
	routeAPIWatchAction               = routeMethodPost + APIPathWatches + "/" + routeVarName + "/" + routeVarAction
	routeAPIWatchProcessKill          = routeMethodPost + APIPathWatches + "/" + routeVarName + "/" + APISegmentProcesses + "/{" + apiParamPID + "}/" + APIActionKill
	routeAPIWatchSeries               = routeMethodGet + APIPathWatches + "/" + routeVarName + "/" + apiSegmentSLA
	routeAPIWatchMetrics              = routeMethodGet + APIPathWatches + "/" + routeVarName + "/" + apiSegmentMetrics
	routeAPINotifiers                 = routeMethodGet + apiPathNotifiers
	routeAPINotifierTest              = routeMethodPost + apiPathNotifiers + "/" + routeVarName + "/" + apiActionTest
	routeAPINotifierAction            = routeMethodPost + apiPathNotifiers + "/" + routeVarName + "/" + routeVarAction
	routeAPIApplications              = routeMethodGet + APIPathApplications
	routeAPIApplicationsRefresh       = routeMethodPost + APIPathApplications + "/" + APISegmentRefresh
	routeAPILibraries                 = routeMethodGet + APIPathLibraries
	routeAPILibrariesRefresh          = routeMethodPost + APIPathLibraries + "/" + APISegmentRefresh
	routeAPIDashboard                 = routeMethodGet + apiPathDashboard
	routeAPIMounts                    = routeMethodGet + apiPathMounts
	routeAPIMountAction               = routeMethodPost + apiPathMounts + "/" + routeVarName + "/" + routeVarAction
	routeAPIMountBlockers             = routeMethodGet + apiPathMounts + "/" + routeVarName + "/" + apiSegmentBlockers
	routeAPIDaemon                    = routeMethodGet + apiPathDaemon
	routeAPIDaemonMetrics             = routeMethodGet + apiPathDaemon + "/" + apiSegmentMetrics
	routeAPIHost                      = routeMethodGet + apiPathHost
	routeAPILocks                     = routeMethodGet + apiPathLocks
	routeAPILockRelease               = routeMethodPost + apiPathLocks + "/" + routeVarService + "/" + apiActionRelease
	routeAPIActivity                  = routeMethodGet + apiPathActivity
	routeAPIMonitoring                = routeMethodGet + apiPathMonitoring
	routeAPIDetail                    = routeMethodGet + APIPathServices + "/" + routeVarName
	routeAPISeries                    = routeMethodGet + APIPathServices + "/" + routeVarName + "/" + apiSegmentSLA
	routeAPIMetrics                   = routeMethodGet + APIPathServices + "/" + routeVarName + "/" + apiSegmentMetrics
	routeAPIServiceButton             = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + apiSegmentButton + "/{" + apiParamButton + "}"
	routeAPIServiceRuntime            = routeMethodGet + APIPathServices + "/" + routeVarName + "/" + apiSegmentRuntime
	routeAPIServiceEvents             = routeMethodGet + APIPathServices + "/" + routeVarName + "/" + apiSegmentEvents
	routeAPIAppEvents                 = routeMethodGet + APIPathApplications + "/" + routeVarName + "/" + apiSegmentEvents
	routeAPIEvents                    = routeMethodGet + APIPathEvents
	routeAPIStream                    = routeMethodGet + apiPathStream
	routeAPIEventsClear               = routeMethodPost + APIPathEventsClear
	routeAPIStateCompact              = routeMethodPost + apiPathState + "/" + apiActionCompact
	routeAPIPanic                     = routeMethodPost + apiPathPanic + "/" + routeVarAction
	routeAPIPreflight                 = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + apiSegmentPreflight
	routeAPISessionClose              = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + apiSegmentSessions + "/{" + apiParamPID + "}/" + apiActionClose
	routeAPISMBSessionClose           = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + apiSegmentSMBSessions + "/{" + apiQueryCheck + "}/" + apiActionClose
	routeAPITerminalSessionClose      = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + apiSegmentTerminalSessions + "/{" + apiQueryCheck + "}/" + apiActionClose
	routeAPIEmptyTerminalSessionClose = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + apiSegmentTerminalSessions + "/{" + apiQueryCheck + "}/" + apiActionCloseEmpty
	routeAPIDBQueryKill               = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + APISegmentDBQueries + "/{" + apiQueryWatch + "}/" + APIActionKill
	routeAPIAction                    = routeMethodPost + APIPathServices + "/" + routeVarName + "/" + routeVarAction
	routeAPIReload                    = routeMethodPost + apiPathReload
)

// Ad-hoc JSON keys used by small HTTP responses without a dedicated struct.
const (
	apiJSONKeyOK     = "ok"
	apiJSONKeyPoints = "points"
	apiJSONKeyPruned = "pruned"
	apiJSONKeySince  = "since"
	apiStatusOK      = string(operation.ResultOK)
	apiStatusOKLine  = apiStatusOK + "\n"
)

// defaultOperationTimeout matches operation.DefaultOperationTimeout when sermod
// does not set OperationTimeout on the server.
const defaultOperationTimeout = operation.DefaultOperationTimeout

// writeTimeoutMargin is added to OperationTimeout so the handler can finish
// writing the JSON response after a long operation completes.
const writeTimeoutMargin = 5 * time.Second

const (
	serverReadHeaderTimeout = 5 * time.Second
	serverReadTimeout       = 15 * time.Second
	serverIdleTimeout       = 60 * time.Second
	serverShutdownTimeout   = 5 * time.Second
)

// minWriteTimeout keeps short read-only requests bounded when OperationTimeout
// is unusually small.
const minWriteTimeout = 30 * time.Second

// Server is the HTTP dashboard. Addr is a host:port; Backend is required. Auth is
// optional (zero value = open). OperationTimeout bounds how long start/stop/restart/reload/resume
// may run and sizes the initial HTTP write deadline; it should be the maximum
// per-service and watch-probe deadline (app.MaxOperationTimeout).
type Server struct {
	Addr    string
	Backend BackendSource
	Auth    Auth
	Logger  *slog.Logger

	// Hostname is the short host identity shown on the /login page so operators
	// and their password managers can tell dashboards apart. The daemon sets
	// it from config.ShortHostname() (same source as ${hostname}).
	Hostname string

	// LoginMessage is web.login_message: a short plain-text note shown under
	// the host name on the /login page. Empty shows none.
	LoginMessage string

	// TrustedProxy is web.trusted_proxy: a loopback peer is the reverse proxy,
	// so the login limit counts the client its X-Forwarded-For names. Without
	// it a local client or an SSH tunnel, also loopback, could pick its key.
	TrustedProxy bool

	// AllowedHosts lists extra hostnames accepted in the Host header when a
	// request needs no credential (open mode or guest: true), e.g. the name of a
	// fronting proxy. localhost, IP-literal Hosts, the bind host and
	// web.public_url's host are always accepted; other names are refused
	// (DNS-rebinding protection). The check needs Addr set (Run always has it)
	// and does not apply when every request needs a credential: a DNS-rebound
	// origin cannot attach one (Basic or the host-scoped session cookie), and
	// proxies keep their Host.
	AllowedHosts []string

	// MaxSeriesWindow caps the history one series request may ask for. Zero uses
	// defaultMaxSeriesWindow; the daemon sets it from engine.retention_1d.
	MaxSeriesWindow time.Duration

	OperationTimeout time.Duration
	// OperationTimeoutSource supplies the active maximum timeout after a daemon
	// reload, including watch probe budgets. It is optional; OperationTimeout
	// remains the fallback.
	OperationTimeoutSource func() time.Duration
	// Readiness is optional; nil makes /readyz report ready (tests).
	Readiness ReadinessChecker

	// Reload, if set, is called for admin POST /api/reload requests. It should
	// trigger a configuration reload (equivalent to SIGHUP on the daemon).
	Reload func() error

	// AccessLog appends operator POST audit records when engine.access is set.
	AccessLog *logfile.Writer

	// AccessLogError, if set, hears of each audit record AccessLog did not take.
	AccessLogError func(error)

	// Changes, if set, enables GET /api/stream: a Server-Sent Events channel
	// that pushes a payload-free "change" signal whenever the daemon emits an
	// event, so connected dashboards refetch immediately instead of waiting
	// for their next poll. Nil disables the endpoint (404).
	Changes *Broadcaster

	started  time.Time       // when the server began serving; for /livez uptime
	shutdown context.Context //nolint:containedctx // daemon lifetime; set in Run. Not a per-request context.

	// sessions holds /login sessions and loginLimiter throttles guessing; both
	// live as long as the server, so a daemon restart logs everyone out. site
	// is Auth.PublicURL parsed once.
	sessions     *sessionStore
	loginLimiter *loginLimiter
	site         publicSite
	cookieName   string
	// now is the clock for sessions and the login limiter; nil is time.Now.
	now func() time.Time
}

type sessionInventorySource interface {
	Sessions(ctx context.Context) SessionInventory
}

// BackendSource hands the server the Backend a request runs against and the
// configuration generation it belongs to; 0 means generations are not tracked.
// The daemon's reloadable holder swaps generations atomically.
type BackendSource interface {
	BeginBackendRead() (Backend, uint64)
}

// Handler returns the router behind the auth middleware: the dashboard at /, the
// service list at /api/services, and POST /api/services/{name}/{action} for
// actions.
func (s *Server) Handler() http.Handler {
	if s.started.IsZero() {
		s.started = time.Now()
	}
	if s.shutdown == nil {
		// Run replaces this with the daemon lifetime; a handler built without
		// Run (tests, embedding) still detaches mutations from the request.
		s.shutdown = context.Background()
	}
	mux := http.NewServeMux()
	mux.HandleFunc(routeIndex, s.handleIndex)
	mux.HandleFunc(routeLoginForm, s.handleLoginForm)
	mux.HandleFunc(routeLoginSubmit, s.handleLoginSubmit)
	mux.HandleFunc(routeLogout, s.handleLogout)
	mux.HandleFunc(routeLivez, s.handleLivez)
	mux.HandleFunc(routeReadyz, s.handleReadyz)
	mux.HandleFunc(routeAPIWhoami, s.handleWhoami)
	mux.HandleFunc(routeAPIDashboard, s.handleDashboard)
	mux.HandleFunc(routeAPISessions, s.handleSessions)
	mux.HandleFunc(routeAPIServices, s.handleServices)
	mux.HandleFunc(routeAPIWatches, s.handleWatches)
	mux.HandleFunc(routeAPIWatchesRefresh, s.handleWatchesRefresh)
	mux.HandleFunc(routeAPIWatchAction, s.handleWatchAction)
	mux.HandleFunc(routeAPIWatchProcessKill, s.handleWatchProcessKill)
	mux.HandleFunc(routeAPIWatchSeries, s.handleWatchSeries)
	mux.HandleFunc(routeAPIWatchMetrics, s.handleWatchMetrics)
	mux.HandleFunc(routeAPINotifiers, s.handleNotifiers)
	mux.HandleFunc(routeAPINotifierTest, s.handleNotifierTest)
	mux.HandleFunc(routeAPINotifierAction, s.handleNotifierAction)
	mux.HandleFunc(routeAPIApplications, s.handleApplications)
	mux.HandleFunc(routeAPIApplicationsRefresh, s.handleApplicationsRefresh)
	mux.HandleFunc(routeAPILibraries, s.handleLibraries)
	mux.HandleFunc(routeAPILibrariesRefresh, s.handleLibrariesRefresh)
	mux.HandleFunc(routeAPIMounts, s.handleMounts)
	mux.HandleFunc(routeAPIMountAction, s.handleMountAction)
	mux.HandleFunc(routeAPIMountBlockers, s.handleMountBlockers)
	mux.HandleFunc(routeAPIDaemon, s.handleDaemon)
	mux.HandleFunc(routeAPIDaemonMetrics, s.handleDaemonMetrics)
	mux.HandleFunc(routeAPIHost, s.handleHost)
	mux.HandleFunc(routeAPILocks, s.handleLocks)
	mux.HandleFunc(routeAPILockRelease, s.handleLockRelease)
	mux.HandleFunc(routeAPIActivity, s.handleActivity)
	mux.HandleFunc(routeAPIMonitoring, s.handleMonitoring)
	mux.HandleFunc(routeAPIDetail, s.handleDetail)
	mux.HandleFunc(routeAPISeries, s.handleSeries)
	mux.HandleFunc(routeAPIMetrics, s.handleMetrics)
	mux.HandleFunc(routeAPIServiceButton, s.handleServiceButton)
	mux.HandleFunc(routeAPIServiceRuntime, s.handleServiceRuntime)
	mux.HandleFunc(routeAPIServiceEvents, s.handleServiceEvents)
	mux.HandleFunc(routeAPIAppEvents, s.handleApplicationEvents)
	mux.HandleFunc(routeAPIEvents, s.handleEvents)
	mux.HandleFunc(routeAPIStream, s.handleStream)
	mux.HandleFunc(routeAPIEventsClear, s.handleEventsClear)
	mux.HandleFunc(routeAPIStateCompact, s.handleStateCompact)
	mux.HandleFunc(routeAPIPanic, s.handlePanic)
	mux.HandleFunc(routeAPIPreflight, s.handlePreflight)
	mux.HandleFunc(routeAPISessionClose, s.handleSSHSessionClose)
	mux.HandleFunc(routeAPISMBSessionClose, s.handleSMBSessionClose)
	mux.HandleFunc(routeAPITerminalSessionClose, s.handleTerminalSessionClose)
	mux.HandleFunc(routeAPIEmptyTerminalSessionClose, s.handleEmptyTerminalSessionClose)
	mux.HandleFunc(routeAPIDBQueryKill, s.handleDBQueryKill)
	mux.HandleFunc(routeAPIAction, s.handleAction)
	mux.HandleFunc(routeAPIReload, s.handleReload)
	return securityHeaders(s.withAccessLog(s.withAuth(mux)))
}

type cspNonceCtxKey struct{}

// securityHeaders adds standard hardening headers to every response. The CSP
// keeps the dashboard self-contained (no external origins). The embedded UI uses
// a per-response nonce for its script block; style-src must rely on
// 'unsafe-inline' alone — the dashboard hides sections and sizes its gauges via
// generated style attributes, and per CSP2 the presence of a nonce in the list
// makes browsers ignore 'unsafe-inline', silently stripping every one of them.
// Style injection cannot exfiltrate here anyway (CSS-loaded images fall under
// img-src, which stays 'self' + data:), while script-src keeps the real
// boundary nonce-strict.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce := cspNonce()
		h := w.Header()
		h.Set(headerXContentTypeOptions, headerValueNoSniff)
		h.Set(headerXFrameOptions, headerValueDeny)
		h.Set(headerReferrerPolicy, headerValueNoReferrer)
		h.Set(headerContentSecurityPolicy, contentSecurityPolicy(nonce))
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), cspNonceCtxKey{}, nonce)))
	})
}

func contentSecurityPolicy(nonce string) string {
	return strings.Join([]string{
		cspDirectiveDefaultSrc,
		cspDirectiveScriptSrcPrefix + nonce + cspNonceSourceSuffix,
		cspDirectiveStyleSrc,
		cspDirectiveImgSrc,
		cspDirectiveBaseURI,
		cspDirectiveFormAction,
		cspDirectiveFrameAncestors,
	}, cspSeparator)
}

func cspNonce() string {
	var b [cspNonceBytes]byte
	_, _ = rand.Read(b[:]) // never fails; see crypto/rand.Read
	return base64.RawStdEncoding.EncodeToString(b[:])
}

func cspNonceFrom(ctx context.Context) string {
	nonce, _ := ctx.Value(cspNonceCtxKey{}).(string)
	return nonce
}

// serverWriteTimeout returns the HTTP write deadline for action handlers that may
// block until a safe operation finishes.
func serverWriteTimeout(maxOp time.Duration) time.Duration {
	if maxOp <= 0 {
		maxOp = defaultOperationTimeout
	}
	return max(maxOp+writeTimeoutMargin, minWriteTimeout)
}

func (s *Server) actionWriteTimeout() time.Duration {
	timeout := s.OperationTimeout
	if s.OperationTimeoutSource != nil {
		if current := s.OperationTimeoutSource(); current > 0 {
			timeout = current
		}
	}
	return serverWriteTimeout(timeout)
}

// extendActionWriteDeadline lets a reloaded operation timeout exceed the
// server's startup write deadline without aborting the browser response after
// the safe operation has completed.
func (s *Server) extendActionWriteDeadline(w http.ResponseWriter) {
	deadline := time.Now().Add(s.actionWriteTimeout())
	if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil && s.Logger != nil {
		s.Logger.Debug("set action response write deadline", "error", err)
	}
}

// operate runs one backend mutation and writes its outcome. It extends the
// response deadline before every backend mutation and again before writing
// its outcome. do receives s.shutdown, the daemon lifetime, instead of the
// request's context on purpose: a start/stop/restart/reload/resume must not be
// aborted by a client disconnect or the generic write deadline, and the
// operation engine applies its own timeout. This is the single place that
// detaches an action from its request.
func (s *Server) operate(w http.ResponseWriter, backend Backend, do func(context.Context, Backend) (bool, any)) {
	s.extendActionWriteDeadline(w)
	ok, res := do(s.shutdown, backend)
	// The engine may have extended a stop's deadline from the unit's own stop
	// timeout, past the estimate the first extension used.
	s.extendActionWriteDeadline(w)
	writeActionResult(w, ok, res)
}

// operateAction is operate for the mutations whose outcome is an ActionResult.
func (s *Server) operateAction(w http.ResponseWriter, backend Backend, run func(context.Context, Backend) ActionResult) {
	s.operate(w, backend, func(ctx context.Context, backend Backend) (bool, any) {
		res := run(ctx, backend)
		return res.OK, res
	})
}

// Listen binds s.Addr. The caller learns of a bind failure before it reports
// the dashboard as listening, then hands the listener to Run.
func (s *Server) Listen(ctx context.Context) (net.Listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.Addr)
	if err != nil {
		return nil, fmt.Errorf("web server listen on %s: %w", s.Addr, err)
	}
	return ln, nil
}

// Run serves on ln until ctx is cancelled, then shuts down gracefully and
// closes ln. Timeouts bound slow clients (the server runs as root, so it is
// hardened by default).
func (s *Server) Run(ctx context.Context, ln net.Listener) error {
	s.shutdown = ctx //nolint:fatcontext // stores the daemon Run cancel for /readyz and in-flight mutations; not nested per request.
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		WriteTimeout:      s.actionWriteTimeout(),
		IdleTimeout:       serverIdleTimeout,
	}
	serveDone := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() { //nolint:gosec // G118: the shutdown deadline must NOT derive from ctx — it is already cancelled here
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
			defer cancel()
			_ = srv.Shutdown(shutCtx) //nolint:contextcheck // detached shutdown deadline; ctx is already cancelled
		case <-serveDone:
		}
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		close(serveDone)
		<-shutdownDone
		return fmt.Errorf("web server serve: %w", err)
	}
	close(serveDone)
	<-shutdownDone
	return nil
}

// writeActionResult writes an action outcome as JSON: 200 when the backend
// accepted it, 409 Conflict when it was rejected.
func writeActionResult(w http.ResponseWriter, ok bool, res any) {
	status := http.StatusOK
	if !ok {
		status = http.StatusConflict
	}
	writeJSON(w, status, res)
}

// backendRead pins one backend generation for the duration of a request. When
// the daemon has no backend yet it answers 503 and reports false, so a handler
// never touches a nil Backend.
//
//nolint:ireturn // The server must return the Backend implementation held by its reloadable seam.
func (s *Server) backendRead(w http.ResponseWriter) (Backend, uint64, bool) {
	if s.Backend != nil {
		if backend, generation := s.Backend.BeginBackendRead(); backend != nil {
			return backend, generation, true
		}
	}
	writeError(w, http.StatusServiceUnavailable, apiErrorBackendUnavailable)
	return nil, 0, false
}

// mutationBackend pins the active backend for one target-scoped mutation and
// rejects a request whose dashboard generation is missing or stale. The returned
// instance is the pin: the action keeps running against the generation whose
// precondition it passed, so a concurrent reload can neither swap service/watch
// identity underneath it nor wait on it.
//
//nolint:ireturn // The mutation must use the selected Backend implementation for its whole lifetime.
func (s *Server) mutationBackend(w http.ResponseWriter, r *http.Request) (Backend, bool) {
	backend, generation, ok := s.backendRead(w)
	if !ok {
		return nil, false
	}
	if generation == 0 {
		return backend, true
	}
	w.Header().Set(HeaderGeneration, strconv.FormatUint(generation, 10))
	raw := strings.TrimSpace(r.Header.Get(HeaderGeneration))
	if raw == "" {
		writeError(w, http.StatusPreconditionRequired, apiErrorGenerationMissing)
		return nil, false
	}
	expected, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || expected == 0 {
		writeError(w, http.StatusBadRequest, apiErrorGenerationInvalid)
		return nil, false
	}
	if expected != generation {
		writeError(w, http.StatusPreconditionFailed, apiErrorGenerationStale)
		return nil, false
	}
	return backend, true
}

// readJSON collects a read response from one backend generation and labels the
// encoded result with that same generation. These reads always answer 200: they
// observe the current snapshot and cannot fail, unlike the stored history the
// series handlers read.
func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, read func(context.Context, Backend) any) {
	backend, generation, ok := s.backendRead(w)
	if !ok {
		return
	}
	s.writeBackendJSON(w, http.StatusOK, read(r.Context(), backend), generation)
}

// writeBackendJSON marks a read response with the generation that produced its
// body, so the browser can reject a response from another daemon reload.
func (*Server) writeBackendJSON(w http.ResponseWriter, status int, v any, generation uint64) {
	if generation > 0 {
		w.Header().Set(HeaderGeneration, strconv.FormatUint(generation, 10))
	}
	writeJSON(w, status, v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	// Encode into a buffer before touching the ResponseWriter so an encoding
	// failure can still surface as a 500 instead of a truncated 200 body.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		http.Error(w, apiErrorEncodeResponse, http.StatusInternalServerError)
		return
	}
	w.Header().Set(headerContentType, contentTypeJSON)
	// API payloads can carry process cmdlines and configuration; keep them out
	// of browser and proxy caches.
	w.Header().Set(headerCacheControl, headerValueNoStore)
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// writeError replies with an ActionResult failure — the uniform error body
// every JSON handler returns.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, ActionResult{OK: false, Message: msg})
}
