package web

import (
	"net/url"
	"strconv"
	"strings"
)

// Shared daemon HTTP contract used by the dashboard and sermoctl. Keep these
// values stable: changing one changes the public daemon API.
const (
	HeaderConfirm    = "X-Sermo-Confirm"
	HeaderCSRF       = "X-Sermo-Csrf"
	HeaderGeneration = "X-Sermo-Generation"
	CSRFHeaderValue  = "1"

	// HeaderRole asks for less than the credential allows: any value but
	// "admin" makes the request read-only. It never gives more.
	HeaderRole = "X-Sermo-Role"
	// HeaderOperator names the person for whom a holder of the runtime token
	// asks, for the access log. Any other credential cannot vouch for a name.
	HeaderOperator = "X-Sermo-Operator"

	APIPathRoot          = "/api"
	APIPathApplications  = APIPathRoot + "/applications"
	APIPathEvents        = APIPathRoot + "/events"
	APIPathEventsClear   = APIPathEvents + "/clear"
	APIPathLibraries     = APIPathRoot + "/libraries"
	APIPathServices      = APIPathRoot + "/services"
	APIPathWatches       = APIPathRoot + "/watches"
	APIPathServiceEvents = "/events"
	APIQueryBefore       = "before"
	APIQueryLimit        = "limit"
	APIQueryName         = "name"

	// APISegmentRefresh closes the manual refresh routes
	// POST /api/applications/refresh, POST /api/libraries/refresh and
	// POST /api/watches/refresh?name=WATCH (name repeatable, none for all).
	APISegmentRefresh = "refresh"

	// APIPathSessions is the session inventory; the segments below build the
	// database statement kill route
	// POST /api/services/{service}/db-queries/{watch}/kill?id=&identity=&mode=.
	APIPathSessions     = APIPathRoot + "/sessions"
	APISegmentDBQueries = "db-queries"
	APIActionKill       = "kill"
	APIQueryID          = "id"
	APIQueryIdentity    = "identity"
	APIQueryMode        = "mode"

	// APISegmentProcesses, APIQueryStartTicks and APIQueryEscalate build the
	// unowned_processes kill route
	// POST /api/watches/{watch}/processes/{pid}/kill?start_ticks=&escalate=.
	// start_ticks is the PID incarnation the watch displayed; the SSH session
	// close route names its session with the same query.
	APISegmentProcesses = "processes"
	APIQueryStartTicks  = "start_ticks"
	APIQueryEscalate    = "escalate"

	// APIQueryBy is the operator-chosen growth of a manual storage expand,
	// POST /api/watches/{watch}/expand?by=SIZE, written as then.expand.by is.
	// Without it the expand grows by the configured then.expand.by.
	APIQueryBy = "by"
)

// RefreshPath is the refresh route of a collection (APIPathApplications,
// APIPathLibraries or APIPathWatches); names pick watches, none means all.
func RefreshPath(collection string, names ...string) string {
	path := collection + "/" + APISegmentRefresh
	if len(names) == 0 {
		return path
	}
	return path + "?" + url.Values{APIQueryName: names}.Encode()
}

// WatchProcessKillPath is the kill route of one process an unowned_processes
// watch lists, without its query string.
func WatchProcessKillPath(watch string, pid int) string {
	return watchPath(watch, APISegmentProcesses, strconv.Itoa(pid), APIActionKill)
}

// DBQueryKillPath is the kill route of one service's db_queries watch, without
// its query string.
func DBQueryKillPath(service, watch string) string {
	return servicePath(service, APISegmentDBQueries, watch, APIActionKill)
}

// SSHSessionClosePath is the close route of one SSH terminal the session
// inventory lists, carrying the identity the inventory displayed.
func SSHSessionClosePath(service string, pid int, startTicks uint64, terminal string, managedByLogind bool) string {
	query := url.Values{}
	query.Set(APIQueryStartTicks, strconv.FormatUint(startTicks, 10))
	query.Set(apiQueryTerminal, terminal)
	if managedByLogind {
		query.Set(apiQueryManagedByLogind, strconv.FormatBool(true))
	}
	return servicePath(service, apiSegmentSessions, strconv.Itoa(pid), apiActionClose) + "?" + query.Encode()
}

// TerminalSessionClosePath is the close route of one tmux or screen session
// the inventory lists, carrying the identity the inventory displayed.
func TerminalSessionClosePath(session TerminalSession) string {
	query := url.Values{}
	query.Set(apiQueryMultiplexer, session.Multiplexer)
	query.Set(apiQuerySession, session.Name)
	query.Set(apiQueryUser, session.User)
	query.Set(APIQueryIdentity, session.Identity)
	return servicePath(session.Service, apiSegmentTerminalSessions, session.Check, apiActionClose) + "?" + query.Encode()
}

// EmptyTerminalSessionClosePath is the route that stops one configured tmux
// server once the daemon proves it holds no session.
func EmptyTerminalSessionClosePath(service, check string) string {
	return servicePath(service, apiSegmentTerminalSessions, check, apiActionCloseEmpty)
}

// SMBSessionClosePath is the close route of one SMB connection the inventory
// lists, carrying the identity the inventory displayed.
func SMBSessionClosePath(session SMBSession) string {
	return servicePath(session.Service, apiSegmentSMBSessions, session.Check, apiActionClose) + "?" +
		url.Values{APIQueryIdentity: {session.Identity}}.Encode()
}

// ServiceButtonPath is the route of one configured operator button.
func ServiceButtonPath(service, button string) string {
	return servicePath(service, apiSegmentButton, button)
}

// WatchExpandPath is the manual expand route of a storage watch; an empty by
// grows the volume by the configured then.expand.by.
func WatchExpandPath(watch, by string) string {
	path := watchPath(watch, apiActionExpand)
	if by == "" {
		return path
	}
	return path + "?" + url.Values{APIQueryBy: {by}}.Encode()
}

// WatchReplicationStartPath is the manual start route of a replication watch.
func WatchReplicationStartPath(watch string) string {
	return watchPath(watch, apiActionReplicationStart)
}

// MountAlertPath is the route that sends a console alert to the users holding
// a mount busy.
func MountAlertPath(name string) string {
	return subjectPath(apiPathMounts, name, apiActionAlert)
}

// WatchProbePath runs one watch's check now.
func WatchProbePath(watch string) string {
	return watchPath(watch, apiActionProbe)
}

// WatchSilencePath silences the alarm of one watch, only while its alarm still
// has revision.
func WatchSilencePath(watch, revision string) string {
	return watchPath(watch, APIActionSilence) + "?" + url.Values{APIQueryRevision: {revision}}.Encode()
}

func servicePath(service string, segments ...string) string {
	return subjectPath(APIPathServices, service, segments...)
}

func watchPath(watch string, segments ...string) string {
	return subjectPath(APIPathWatches, watch, segments...)
}

// subjectPath joins one or more segments under the API path of one named
// subject of collection, escaping the name and each segment.
func subjectPath(collection, name string, segments ...string) string {
	escaped := make([]string, len(segments))
	for i, segment := range segments {
		escaped[i] = url.PathEscape(segment)
	}
	return collection + "/" + url.PathEscape(name) + "/" + strings.Join(escaped, "/")
}
