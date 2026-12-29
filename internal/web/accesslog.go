package web

import (
	"context"
	"net/http"
	"strings"
	"time"
)

const (
	accessActorAnonymous = "anonymous"
	accessSourceWeb      = "web"
	accessFieldAction    = "action"
	accessFieldActor     = "actor"
	accessFieldMethod    = "method"
	accessFieldOperator  = "operator"
	accessFieldPath      = "path"
	accessFieldQuery     = "query"
	accessFieldSource    = "source"
	accessFieldStatus    = "status"
	accessFieldTarget    = "target"
	accessFieldTime      = "time"
)

const (
	apiAccessRootMinSegments = 2
	apiAccessRootSegment     = 0
	apiAccessResourceSegment = 1
	apiAccessTargetSegments  = 3
	apiAccessTargetSegment   = 2
	apiAccessActionSegments  = 4
	// apiAccessNestedActionSegments is /api/<resource>/<target>/<kind>/<item>/<action>.
	apiAccessNestedActionSegments = 6
)

type accessStatusRecorder struct {
	http.ResponseWriter
	status int
}

type accessActorCtxKey struct{}

// accessActorState carries the role already resolved by withAuth, and the person
// that the holder of the runtime token named, back to the outer access-log
// middleware. The pointer is request-local and written before
// the authorized handler runs, so logging never needs to authenticate again.
type accessActorState struct {
	role     string
	operator string
}

func publishAccessActor(ctx context.Context, role, operator string) {
	actor, _ := ctx.Value(accessActorCtxKey{}).(*accessActorState)
	if actor != nil {
		actor.role = role
		actor.operator = operator
	}
}

func (r *accessStatusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap keeps optional ResponseWriter capabilities available through the
// access-log middleware, including ResponseController write deadlines used by
// long-running safe operations.
func (r *accessStatusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (s *Server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.AccessLog == nil || isReadMethod(r.Method) || !auditedPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		actor := &accessActorState{}
		r = r.WithContext(context.WithValue(r.Context(), accessActorCtxKey{}, actor))
		rec := accessStatusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(&rec, r)
		s.recordWebAccess(r, rec.status, *actor)
	})
}

// auditedPath reports whether a state-changing request to path is an operator
// action worth an audit record: every API mutation, plus logging in and out.
func auditedPath(path string) bool {
	return strings.HasPrefix(path, apiPathPrefix) || path == routePathLogin || path == routePathLogout
}

func (s *Server) recordWebAccess(r *http.Request, status int, actor accessActorState) {
	target, action := parseAPIAccessTarget(r.URL.Path)
	if actor.role == "" {
		actor.role = accessActorAnonymous
	}
	entry := map[string]any{
		accessFieldTime:   time.Now().UTC().Format(time.RFC3339),
		accessFieldSource: accessSourceWeb,
		accessFieldActor:  actor.role,
		accessFieldMethod: r.Method,
		accessFieldPath:   r.URL.Path,
		accessFieldStatus: status,
		accessFieldTarget: target,
		accessFieldAction: action,
	}
	if actor.operator != "" {
		entry[accessFieldOperator] = actor.operator
	}
	// Query parameters change what an action does (umount?force=1&lazy=1&kill=1,
	// clear?before=, release?name=), so the audit record must keep them. CSRF
	// travels in a header, never in the query, so logging the raw string is safe.
	if q := r.URL.RawQuery; q != "" {
		entry[accessFieldQuery] = q
	}
	if err := s.AccessLog.Write(entry); err != nil && s.AccessLogError != nil {
		s.AccessLogError(err)
	}
}

func parseAPIAccessTarget(path string) (target, action string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < apiAccessRootMinSegments || parts[apiAccessRootSegment] != apiSegmentRoot {
		return "", ""
	}
	switch parts[apiAccessResourceSegment] {
	case apiSegmentServices, apiSegmentWatches, apiSegmentMounts, apiSegmentNotifiers:
		if len(parts) == apiAccessTargetSegments && parts[apiAccessTargetSegment] == APISegmentRefresh {
			// A collection action (/watches/refresh) names no target.
			action = APISegmentRefresh
			break
		}
		if len(parts) >= apiAccessTargetSegments {
			target = parts[apiAccessTargetSegment]
		}
		switch {
		case len(parts) >= apiAccessNestedActionSegments:
			// A nested route (/services/x/sessions/{pid}/close) names its
			// action after the item it acts on.
			action = parts[len(parts)-1]
		case len(parts) >= apiAccessActionSegments:
			// A flat route (/services/x/restart, /services/x/button/{name})
			// names it right after the target.
			action = parts[apiAccessActionSegments-1]
		}
	case apiSegmentLocks:
		if len(parts) >= apiAccessTargetSegments {
			target = parts[apiAccessTargetSegment]
			action = apiActionRelease
		}
	case apiSegmentEvents, apiSegmentState:
		switch {
		case len(parts) >= apiAccessTargetSegments:
			action = parts[apiAccessTargetSegment]
		case parts[apiAccessResourceSegment] == apiSegmentEvents:
			action = apiActionClear
		default:
			action = apiActionCompact
		}
	case apiSegmentReload:
		action = apiActionReload
	default:
		if len(parts) >= apiAccessTargetSegments {
			action = parts[apiAccessTargetSegment]
		}
	}
	return target, action
}
