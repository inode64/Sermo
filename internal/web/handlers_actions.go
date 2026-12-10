package web

import (
	"context"
	"net/http"
	"time"

	"sermo/internal/operation"
)

// monitorActions and watchOperateActions are the non-operation action verbs the API accepts.
var monitorActions = map[string]bool{apiActionMonitor: true, apiActionUnmonitor: true}

var muteActions = map[string]bool{APIActionMute: true, APIActionUnmute: true}

var watchOperateActions = map[string]bool{apiActionExpand: true, apiActionProbe: true, APIActionSilence: true, apiActionPause: true, apiActionResume: true, apiActionReplicationStart: true}

// handlePanic enables (action "on") or disables (action "off") the daemon-wide
// panic mode. It is admin-only (POST gated by withAuth) and CSRF-protected.
func (s *Server) handlePanic(w http.ResponseWriter, r *http.Request) {
	var on bool
	switch r.PathValue(apiParamAction) {
	case apiActionPanicOn:
		on = true
	case apiActionPanicOff:
		on = false
	default:
		writeJSON(w, http.StatusBadRequest, ActionResult{OK: false, Message: apiErrorPanicAction})
		return
	}
	backend, _, ok := s.backendRead(w)
	if !ok {
		return
	}
	s.operate(w, backend, func(ctx context.Context, backend Backend) (bool, any) {
		res := backend.SetPanic(ctx, on)
		return res.OK, res
	})
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.mutationBackend(w, r)
	if !ok {
		return
	}
	name := r.PathValue(apiParamName)
	action := r.PathValue(apiParamAction)
	switch {
	case operation.IsServiceAction(action):
		opts := OperateOpts{NoCascade: queryBool(r, apiQueryNoCascade)}
		s.operate(w, backend, func(ctx context.Context, backend Backend) (bool, any) {
			res := backend.Operate(ctx, name, action, opts)
			return res.OK, res
		})
	case monitorActions[action]:
		writeMonitorAction(w, backend.SetMonitored(r.Context(), name, action == apiActionMonitor))
	case muteActions[action]:
		if d, ok := muteDuration(w, r, action); ok {
			writeMonitorAction(w, backend.SetServiceNotifyMute(r.Context(), name, d))
		}
	default:
		writeError(w, http.StatusBadRequest, apiErrorUnknownActionPrefix+action)
	}
}

// handleServiceButton runs one configured operator button. Buttons are
// explicit admin commands, so the route shares the mutation gates (admin,
// CSRF, generation) with every other action.
func (s *Server) handleServiceButton(w http.ResponseWriter, r *http.Request) {
	s.mutateAction(w, r, func(ctx context.Context, backend Backend) ActionResult {
		return backend.ServiceButton(ctx, r.PathValue(apiParamName), r.PathValue(apiParamButton))
	})
}

func (s *Server) handleWatchAction(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.mutationBackend(w, r)
	if !ok {
		return
	}
	name := r.PathValue(apiParamName)
	action := r.PathValue(apiParamAction)
	if watchOperateActions[action] {
		s.operate(w, backend, func(ctx context.Context, backend Backend) (bool, any) {
			var res ActionResult
			switch action {
			case apiActionExpand:
				res = backend.ExpandWatch(ctx, name, r.URL.Query().Get(APIQueryBy))
			case apiActionProbe:
				res = backend.ProbeWatch(ctx, name)
			case APIActionSilence:
				res = backend.SilenceWatchAlarm(ctx, name, r.URL.Query().Get(APIQueryRevision))
			case apiActionReplicationStart:
				res = backend.ControlReplication(ctx, name)
			default:
				res = backend.ControlRAID(ctx, name, action, r.Header.Get(HeaderConfirm))
			}
			return res.OK, res
		})
		return
	}
	if muteActions[action] {
		if d, ok := muteDuration(w, r, action); ok {
			writeMonitorAction(w, backend.SetWatchNotifyMute(r.Context(), name, d))
		}
		return
	}
	if !monitorActions[action] {
		writeError(w, http.StatusBadRequest, apiErrorUnknownActionPrefix+action)
		return
	}
	writeMonitorAction(w, backend.SetWatchMonitored(r.Context(), name, action == apiActionMonitor))
}

// muteDuration reads a mute's for duration; an unmute takes none and reads as
// zero. The backend owns the bounds, so only a missing or unparsable value is
// refused here.
func muteDuration(w http.ResponseWriter, r *http.Request, action string) (time.Duration, bool) {
	if action == APIActionUnmute {
		return 0, true
	}
	d, ok := positiveDuration(r.URL.Query().Get(APIQueryFor))
	if !ok {
		writeError(w, http.StatusBadRequest, apiErrorMuteForRequired)
		return 0, false
	}
	return d, true
}

// A refreshed watch cycle can run that watch's actions, so a refresh shares
// the mutation gates.
func (s *Server) handleApplicationsRefresh(w http.ResponseWriter, r *http.Request) {
	s.mutateAction(w, r, func(ctx context.Context, backend Backend) ActionResult { return backend.RefreshApplications(ctx) })
}

func (s *Server) handleLibrariesRefresh(w http.ResponseWriter, r *http.Request) {
	s.mutateAction(w, r, func(ctx context.Context, backend Backend) ActionResult { return backend.RefreshLibraries(ctx) })
}

func (s *Server) handleWatchesRefresh(w http.ResponseWriter, r *http.Request) {
	names := r.URL.Query()[APIQueryName]
	s.mutateAction(w, r, func(ctx context.Context, backend Backend) ActionResult { return backend.RefreshWatches(ctx, names) })
}

// mutateAction runs one backend action whose outcome is an ActionResult behind
// the mutation gates (admin, CSRF, generation) and writes it.
func (s *Server) mutateAction(w http.ResponseWriter, r *http.Request, run func(context.Context, Backend) ActionResult) {
	backend, ok := s.mutationBackend(w, r)
	if !ok {
		return
	}
	s.operate(w, backend, func(ctx context.Context, backend Backend) (bool, any) {
		res := run(ctx, backend)
		return res.OK, res
	})
}

func writeMonitorAction(w http.ResponseWriter, err error) {
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ActionResult{OK: true})
}

func (s *Server) handleReload(w http.ResponseWriter, _ *http.Request) {
	if s.Reload == nil {
		writeError(w, http.StatusServiceUnavailable, apiErrorReloadUnavailable)
		return
	}
	if err := s.Reload(); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ActionResult{OK: true, Message: apiMessageReloadRequested})
}
