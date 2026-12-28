package web

import (
	"context"
	"net/http"
	"slices"
)

func (s *Server) handleServices(w http.ResponseWriter, r *http.Request) {
	s.readJSON(w, r, func(ctx context.Context, backend Backend) any { return backend.Services(ctx) })
}

func (s *Server) handleWatches(w http.ResponseWriter, r *http.Request) {
	// The hook argv is served after ${env:…} expansion, so it can carry a secret
	// the operator deliberately kept out of the config file.
	readGuestRedacted(s, w, r, Backend.Watches, redactWatchHookCommands)
}

// readGuestRedacted serves one backend list, passing it through redact for
// read-only viewers.
func readGuestRedacted[T any](s *Server, w http.ResponseWriter, r *http.Request,
	read func(Backend, context.Context) []T, redact func([]T) []T,
) {
	s.readJSON(w, r, func(ctx context.Context, backend Backend) any {
		items := read(backend, ctx)
		if roleFrom(ctx) == roleGuest {
			items = redact(items)
		}
		return items
	})
}

func (s *Server) handleNotifiers(w http.ResponseWriter, r *http.Request) {
	s.readJSON(w, r, func(ctx context.Context, backend Backend) any { return backend.Notifiers(ctx) })
}

func (s *Server) handleNotifierTest(w http.ResponseWriter, r *http.Request) {
	s.mutateAction(w, r, func(ctx context.Context, backend Backend) ActionResult {
		return backend.TestNotifier(ctx, r.PathValue(apiParamName))
	})
}

// handleNotifierAction mutes or unmutes one notifier; its test has its own
// route.
func (s *Server) handleNotifierAction(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.mutationBackend(w, r)
	if !ok {
		return
	}
	action := r.PathValue(apiParamAction)
	if !muteActions[action] {
		writeError(w, http.StatusBadRequest, apiErrorUnknownActionPrefix+action)
		return
	}
	if d, ok := muteDuration(w, r, action); ok {
		writeMonitorAction(w, backend.SetNotifierNotifyMute(r.Context(), r.PathValue(apiParamName), d))
	}
}

func (s *Server) handleApplications(w http.ResponseWriter, r *http.Request) {
	s.readJSON(w, r, func(ctx context.Context, backend Backend) any { return backend.Applications(ctx) })
}

func (s *Server) handleLibraries(w http.ResponseWriter, r *http.Request) {
	s.readJSON(w, r, func(ctx context.Context, backend Backend) any { return backend.Libraries(ctx) })
}

func (s *Server) handleLocks(w http.ResponseWriter, r *http.Request) {
	backend, generation, ok := s.backendRead(w)
	if !ok {
		return
	}
	locks, err := backend.Locks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeBackendJSON(w, http.StatusOK, locks, generation)
}

func (s *Server) handleLockRelease(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.mutationBackend(w, r)
	if !ok {
		return
	}
	res := backend.ReleaseLock(r.Context(), r.PathValue(apiParamService), r.URL.Query().Get(APIQueryName))
	writeActionResult(w, res.OK, res)
}

// handleNamed answers a lookup keyed by the request's name path parameter:
// 404 with notFoundMsg when fn reports no match, the JSON result otherwise.
func handleNamed[T any](s *Server, w http.ResponseWriter, r *http.Request, notFoundMsg string, fn func(Backend, context.Context, string) (T, bool)) {
	backend, generation, ok := s.backendRead(w)
	if !ok {
		return
	}
	res, ok := fn(backend, r.Context(), r.PathValue(apiParamName))
	if !ok {
		writeError(w, http.StatusNotFound, notFoundMsg)
		return
	}
	s.writeBackendJSON(w, http.StatusOK, res, generation)
}

func (s *Server) handleDetail(w http.ResponseWriter, r *http.Request) {
	handleNamed(s, w, r, apiErrorUnknownService, func(backend Backend, ctx context.Context, name string) (Detail, bool) {
		d, ok := backend.Detail(ctx, name)
		if ok && roleFrom(ctx) == roleGuest {
			d.Processes = redactProcessCmdlines(d.Processes)
		}
		return d, ok
	})
}

// Command-line arguments can carry secrets (tokens, passwords); read-only
// viewers get only the executable. The redactors clone before trimming so the
// backend's own slices are never mutated.

func redactProcessCmdlines(procs []Process) []Process {
	return redactCloned(procs, func(p *Process) { p.Cmdline = executableOnly(p.Cmdline) })
}

func redactWatchHookCommands(watches []Watch) []Watch {
	return redactCloned(watches, func(w *Watch) { w.HookCommand = executableOnly(w.HookCommand) })
}

func redactMountCmdlines(mounts []Mount) []Mount {
	return redactCloned(mounts, func(m *Mount) { m.Blockers = redactBlockerCmdlines(m.Blockers) })
}

func redactBlockerCmdlines(blockers []MountBlocker) []MountBlocker {
	return redactCloned(blockers, func(b *MountBlocker) { b.Cmdline = executableOnly(b.Cmdline) })
}

// redactCloned applies redact to every element of a clone of items, leaving
// the backend's own slice untouched.
func redactCloned[T any](items []T, redact func(*T)) []T {
	out := slices.Clone(items)
	for i := range out {
		redact(&out[i])
	}
	return out
}

// executableOnly trims a command line to its argv[0].
func executableOnly(cmdline []string) []string {
	if len(cmdline) > 1 {
		return cmdline[:1]
	}
	return cmdline
}

func (s *Server) handleServiceRuntime(w http.ResponseWriter, r *http.Request) {
	handleNamed(s, w, r, apiErrorUnknownService, func(backend Backend, ctx context.Context, name string) (ServiceRuntimeMetrics, bool) {
		return backend.ServiceRuntime(ctx, name, s.seriesSince(r))
	})
}

func (s *Server) handlePreflight(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.mutationBackend(w, r)
	if !ok {
		return
	}
	s.extendActionWriteDeadline(w)
	res, found := backend.Preflight(r.Context(), r.PathValue(apiParamName))
	if !found {
		writeError(w, http.StatusNotFound, apiErrorUnknownService)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
