package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/severity"
	"sermo/internal/state"
)

// CheckSnapshot is the last observed result of one check, for the web detail view.
// Its fields are owned by the persisted record so memory and storage cannot
// silently diverge. Data is cloned when publishing mutable check results; the
// store serializes writes and returns freshly decoded maps on reads.
type CheckSnapshot state.CheckSnapshotRecord

func (c CheckSnapshot) healthy() bool {
	return c.Observation.Healthy()
}

// severityOr is the grade the snapshot's result carried, or declared when it
// carries none: records persisted before the grade was stored, and checks that
// neither graded themselves nor received a declaration.
func (c CheckSnapshot) severityOr(declared severity.Level) severity.Level {
	return severity.Resolve(severity.Level(c.Severity), declared)
}

// Snapshots holds each service's most recent check results so the web UI can show
// them without re-running the checks. A cycle that runs checks publishes them; a
// skipped cycle leaves the previous publication. The web reads. Safe for
// concurrent use.
type Snapshots struct {
	mu          sync.RWMutex
	now         func() time.Time
	byService   map[string]map[string]CheckSnapshot
	persistence *snapshotPersistence // nil without a store
	reportError func(error)
}

// NewSnapshots returns an empty registry.
func NewSnapshots() *Snapshots {
	return &Snapshots{now: time.Now, byService: map[string]map[string]CheckSnapshot{}}
}

type serviceSnapshotStore interface {
	ServiceCheckSnapshots() (map[string]map[string]state.CheckSnapshotRecord, error)
	UpdateServiceCheckSnapshots(deltas map[string]state.CheckSnapshotDelta) error
}

// NewPersistentSnapshots returns a registry hydrated from store and persists
// the readings future publishes change back to it.
func NewPersistentSnapshots(store serviceSnapshotStore, reportError func(error)) (*Snapshots, error) {
	s := NewSnapshots()
	byService, persistence, err := hydrateSnapshots(store.ServiceCheckSnapshots, true, store.UpdateServiceCheckSnapshots, "service")
	s.byService, s.persistence, s.reportError = byService, persistence, reportError
	return s, err
}

// hydrateSnapshots loads one registry's persisted snapshots by group and the
// persistence that writes their changes back. A partial load still hydrates
// the decodable rows; the error names the ones it skipped.
func hydrateSnapshots(load func() (map[string]map[string]state.CheckSnapshotRecord, error), dropMissing bool,
	write func(map[string]state.CheckSnapshotDelta) error, what string,
) (map[string]map[string]CheckSnapshot, *snapshotPersistence, error) {
	records, err := load()
	byGroup := make(map[string]map[string]CheckSnapshot, len(records))
	for group, rows := range records {
		byGroup[group] = snapshotsFromRecords(rows)
	}
	if err != nil {
		err = fmt.Errorf("load %s check snapshots: %w", what, err)
	}
	return byGroup, newSnapshotPersistence(records, dropMissing, write), err
}

func (s *Snapshots) publishConfigured(service string, cache map[string]checks.Result, ran map[string]bool, checkTypes map[string]string, configID string) {
	if s == nil {
		return
	}
	now := clockOrNow(s.now)
	at := now()
	s.mu.Lock()
	prior := s.byService[service]
	m := make(map[string]CheckSnapshot, len(cache))
	for name, r := range cache {
		cs := checkSnapshotFromResult(r)
		cs.CheckType, cs.ConfigID, cs.Ran = checkTypes[name], configID, ran[name]
		if ran[name] {
			cs.At = at
		} else if prev, ok := prior[name]; ok && !prev.At.IsZero() {
			cs.At = prev.At
		}
		m[name] = cs
	}
	s.byService[service] = m
	s.mu.Unlock()
	if s.persistence != nil && s.persistence.changed(service, m) {
		if err := s.persistence.persist([]string{service}, s.Get, false); err != nil {
			s.reportStoreError(err)
		}
	}
}

// Flush writes every published reading whose time is newer than its stored
// row. Publishes skip a reading that did not change; sermod flushes when it
// stops so the next start hydrates each reading with the time it was taken.
func (s *Snapshots) Flush() {
	if s == nil {
		return
	}
	if err := s.persistence.flush(&s.mu, s.byService, s.Get); err != nil {
		s.reportStoreError(err)
	}
}

// retain drops the readings of services the configuration no longer runs, so one
// configured again opens its check episodes from scratch. One whose stored rows
// cannot be deleted is dropped again at the next reload or start.
func (s *Snapshots) retain(keep func(service string) bool) {
	if s == nil {
		return
	}
	if err := s.persistence.retain(&s.mu, s.byService, keep, s.Get); err != nil {
		s.reportStoreError(err)
	}
}

// Get returns a service's last check snapshot (check name -> result), or nil if it
// has not been observed yet. The returned map is immutable (publishConfigured
// swaps whole maps), so the caller may read it without copying.
func (s *Snapshots) Get(service string) map[string]CheckSnapshot {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byService[service]
}

// WatchSnapshots holds each host watch's latest daemon-cycle check result. The
// web UI reads this registry so /api/watches does not start probes of its own.
type WatchSnapshots struct {
	mu          sync.RWMutex
	now         func() time.Time
	byWatch     map[string]map[string]CheckSnapshot
	persistence *snapshotPersistence // nil without a store
	reportError func(error)
}

// NewWatchSnapshots returns an empty host-watch result registry.
func NewWatchSnapshots() *WatchSnapshots {
	return &WatchSnapshots{now: time.Now, byWatch: map[string]map[string]CheckSnapshot{}}
}

type watchSnapshotStore interface {
	WatchCheckSnapshots() (map[string]map[string]state.CheckSnapshotRecord, error)
	UpdateWatchCheckSnapshots(deltas map[string]state.CheckSnapshotDelta) error
}

// NewPersistentWatchSnapshots returns a host-watch registry hydrated from store
// and persists the readings future publishes change back to it.
func NewPersistentWatchSnapshots(store watchSnapshotStore, reportError func(error)) (*WatchSnapshots, error) {
	s := NewWatchSnapshots()
	byWatch, persistence, err := hydrateSnapshots(store.WatchCheckSnapshots, false, store.UpdateWatchCheckSnapshots, "watch")
	s.byWatch, s.persistence, s.reportError = byWatch, persistence, reportError
	return s, err
}

func (s *WatchSnapshots) publishConfigured(watch, checkType string, r checks.Result, configID string) {
	if s == nil {
		return
	}
	now := clockOrNow(s.now)
	slot := watchResultSlot(r)
	snap := checkSnapshotFromResult(r)
	snap.CheckType, snap.ConfigID, snap.Ran, snap.At = checkType, configID, true, now()
	s.mu.Lock()
	if s.byWatch[watch] == nil {
		s.byWatch[watch] = map[string]CheckSnapshot{}
	}
	s.byWatch[watch][slot] = snap
	s.mu.Unlock()
	if s.persistence != nil && s.persistence.changed(watch, map[string]CheckSnapshot{slot: snap}) {
		if err := s.persistence.persist([]string{watch}, s.slots, false); err != nil {
			s.reportStoreError(err)
		}
	}
}

// slots copies a watch's published snapshots; publishes update the map in
// place.
func (s *WatchSnapshots) slots(watch string) map[string]CheckSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.byWatch[watch])
}

// Flush writes every published reading whose time is newer than its stored
// row, like Snapshots.Flush.
func (s *WatchSnapshots) Flush() {
	if s == nil {
		return
	}
	if err := s.persistence.flush(&s.mu, s.byWatch, s.slots); err != nil {
		s.reportStoreError(err)
	}
}

// retain drops the readings of watches the configuration no longer builds, like
// Snapshots.retain: a db_queries watch restores its open incidents from them.
func (s *WatchSnapshots) retain(keep func(watch string) bool) {
	if s == nil {
		return
	}
	if err := s.persistence.retain(&s.mu, s.byWatch, keep, s.slots); err != nil {
		s.reportStoreError(err)
	}
}

// Get returns the latest result snapshots for a watch and check type, sorted by
// stable slot. Results from a previous config generation with the same watch
// name but a different check type are ignored.
func (s *WatchSnapshots) Get(watch, checkType string) []CheckSnapshot {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	slots := s.byWatch[watch]
	if len(slots) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(slots))
	out := make([]CheckSnapshot, 0, len(keys))
	for _, key := range keys {
		snap := slots[key]
		if snap.CheckType != checkType {
			continue
		}
		out = append(out, snap)
	}
	return out
}

func watchResultSlot(r checks.Result) string {
	if metric := cfgval.String(r.Data[checks.DataKeyMetric]); metric != "" {
		return checks.DataKeyMetric + ":" + metric
	}
	if r.Check != "" {
		return r.Check
	}
	return checks.DataKeyResult
}

func snapshotsFromRecords(records map[string]state.CheckSnapshotRecord) map[string]CheckSnapshot {
	out := make(map[string]CheckSnapshot, len(records))
	for name, rec := range records {
		out[name] = CheckSnapshot(rec)
	}
	return out
}

func checkSnapshotFromResult(result checks.Result) CheckSnapshot {
	return CheckSnapshot{
		Observation: result.Observation(),
		OK:          result.OK, Condition: result.Condition, Optional: result.Optional, Skipped: result.Skipped,
		Unavailable: result.Unavailable, Message: result.Message, Data: maps.Clone(result.Data), Severity: result.Severity.String(),
	}
}

func (s *Snapshots) reportStoreError(err error) { reportCallbackError(s.reportError, err) }

func (s *WatchSnapshots) reportStoreError(err error) { reportCallbackError(s.reportError, err) }

const invalidSnapshotConfigID = "invalid"

// snapshotConfigID is a stable identity of one check-producing configuration
// tree. Callers compute it once when building a producer or reader, never
// during a cycle. encoding/json sorts map keys, so independent resolutions of
// the same tree agree.
func snapshotConfigID(tree map[string]any) string {
	data, err := json.Marshal(tree)
	if err != nil {
		return invalidSnapshotConfigID
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func watchSnapshotConfigID(entry map[string]any) string {
	return snapshotConfigID(map[string]any{
		config.WatchKeyCheck:  entry[config.WatchKeyCheck],
		config.SectionMetrics: entry[config.SectionMetrics],
	})
}

func serviceSnapshotConfigID(tree map[string]any) string {
	return snapshotConfigID(map[string]any{config.SectionChecks: tree[config.SectionChecks]})
}

func snapshotConfigMatches(expected, actual string) bool {
	return expected != invalidSnapshotConfigID && expected == actual
}
