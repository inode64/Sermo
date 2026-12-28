package app

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"sermo/internal/state"
)

// snapshotPersistence keeps a snapshot registry's store rows in step with its
// published readings while writing only what changed. A cycle that re-ran a
// check and got the same reading leaves the stored row, and its older time,
// alone; Flush writes those times when sermod stops cleanly, so the next start
// hydrates current readings. After a crash the unchanged rows load with the
// time they were last written, and freshness marks them stale until their
// first cycle.
type snapshotPersistence struct {
	// writeMu serializes store writes so an older delta never lands after a
	// newer one; mu guards stored and is never held across a write.
	writeMu sync.Mutex
	mu      sync.Mutex
	stored  map[string]map[string]storedSnapshot
	// dropMissing deletes a stored row its group no longer publishes: a service
	// publishes its whole check set every cycle, a watch one slot at a time. A
	// group without any reading loses its rows either way (see retain).
	dropMissing bool
	write       func(map[string]state.CheckSnapshotDelta) error
}

func newSnapshotPersistence(records map[string]map[string]state.CheckSnapshotRecord, dropMissing bool, write func(map[string]state.CheckSnapshotDelta) error) *snapshotPersistence {
	p := &snapshotPersistence{stored: make(map[string]map[string]storedSnapshot, len(records)), dropMissing: dropMissing, write: write}
	for group, rows := range records {
		stored := make(map[string]storedSnapshot, len(rows))
		for name, rec := range rows {
			stored[name] = newStoredSnapshot(CheckSnapshot(rec))
		}
		p.stored[group] = stored
	}
	return p
}

// changed reports whether published holds a reading group's stored rows do not
// (or, with dropMissing, lacks one they hold).
func (p *snapshotPersistence) changed(group string, published map[string]CheckSnapshot) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	stored := p.stored[group]
	for name, snap := range published {
		row, ok := stored[name]
		if !ok || !row.sameReading(newStoredSnapshot(snap), false) {
			return true
		}
	}
	if p.dropMissing {
		for name := range stored {
			if _, ok := published[name]; !ok {
				return true
			}
		}
	}
	return false
}

// persist writes, in one store call, the rows of groups whose reading differs
// from the stored row, or whose time does too when withTime is set. current
// returns a group's published snapshots; it is read once writeMu is held, so
// the store ends with the latest of concurrent publishes. A failed write leaves
// stored as it was, and the next publish of that group retries. A reading
// whose data cannot be encoded (a NaN, say) is reported and left out, so it
// never keeps the other rows of the call from being written.
func (p *snapshotPersistence) persist(groups []string, current func(string) map[string]CheckSnapshot, withTime bool) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	published := make(map[string]map[string]CheckSnapshot, len(groups))
	for _, group := range groups {
		published[group] = current(group)
	}
	deltas := map[string]state.CheckSnapshotDelta{}
	written := map[string]map[string]storedSnapshot{}
	var unencodable []error
	p.mu.Lock()
	for group, snaps := range published {
		delta, rows, errs := p.deltaLocked(group, snaps, withTime)
		unencodable = append(unencodable, errs...)
		if len(delta.Upsert) > 0 || len(delta.Delete) > 0 {
			deltas[group], written[group] = delta, rows
		}
	}
	p.mu.Unlock()
	if len(deltas) == 0 {
		return errors.Join(unencodable...)
	}
	if err := p.write(deltas); err != nil {
		return errors.Join(append(unencodable, err)...)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for group, delta := range deltas {
		stored := p.stored[group]
		if stored == nil {
			stored = map[string]storedSnapshot{}
			p.stored[group] = stored
		}
		maps.Copy(stored, written[group])
		for _, name := range delta.Delete {
			delete(stored, name)
		}
	}
	return errors.Join(unencodable...)
}

// deltaLocked compares one group's published snapshots with its stored rows:
// the delta to write, the rows it stores, and the readings left out because
// their data cannot be encoded. p.mu must be held.
func (p *snapshotPersistence) deltaLocked(group string, snaps map[string]CheckSnapshot, withTime bool) (state.CheckSnapshotDelta, map[string]storedSnapshot, []error) {
	stored := p.stored[group]
	var delta state.CheckSnapshotDelta
	var unencodable []error
	rows := map[string]storedSnapshot{}
	for name, snap := range snaps {
		row := newStoredSnapshot(snap)
		if row.encodeErr != nil {
			unencodable = append(unencodable, fmt.Errorf("check snapshot %s/%s: %w", group, name, row.encodeErr))
			continue
		}
		if prev, ok := stored[name]; ok && prev.sameReading(row, withTime) {
			continue
		}
		if delta.Upsert == nil {
			delta.Upsert = map[string]state.CheckSnapshotRecord{}
		}
		delta.Upsert[name] = state.CheckSnapshotRecord(snap)
		rows[name] = row
	}
	if p.dropMissing || len(snaps) == 0 {
		for name := range stored {
			if _, ok := snaps[name]; !ok {
				delta.Delete = append(delta.Delete, name)
			}
		}
	}
	return delta, rows, unencodable
}

// flush writes every published reading of published whose time is newer than
// its stored row; mu is the registry lock guarding published. A nil
// persistence (no store) writes nothing.
func (p *snapshotPersistence) flush(mu *sync.RWMutex, published map[string]map[string]CheckSnapshot, current func(string) map[string]CheckSnapshot) error {
	if p == nil {
		return nil
	}
	mu.RLock()
	groups := slices.Sorted(maps.Keys(published))
	mu.RUnlock()
	return p.persist(groups, current, true)
}

// retain drops the groups keep rejects from published and deletes their rows; mu
// is the registry lock guarding published. A nil persistence (no store) only
// drops them.
func (p *snapshotPersistence) retain(mu *sync.RWMutex, published map[string]map[string]CheckSnapshot, keep func(string) bool, current func(string) map[string]CheckSnapshot) error {
	var dropped []string
	mu.Lock()
	for group := range published {
		if !keep(group) {
			delete(published, group)
			dropped = append(dropped, group)
		}
	}
	mu.Unlock()
	if p == nil {
		return nil
	}
	return p.persist(dropped, current, false)
}

// storedSnapshot is the row the store holds for one reading: the snapshot
// without its data map, which is kept in the store's encoding so a reading
// decoded from the store and one fresh from a check compare equal.
type storedSnapshot struct {
	snap CheckSnapshot
	data string
	// encodeErr is why the data cannot be stored: such a reading never equals
	// a stored row, and persist reports it instead of writing it.
	encodeErr error
}

func newStoredSnapshot(snap CheckSnapshot) storedSnapshot {
	data, err := state.EncodeCheckSnapshotData(snap.Data)
	snap.Data = nil
	return storedSnapshot{snap: snap, data: data, encodeErr: err}
}

// sameReading reports whether two rows hold the same reading; withTime also
// requires the same time.
func (a storedSnapshot) sameReading(b storedSnapshot, withTime bool) bool {
	if a.encodeErr != nil || b.encodeErr != nil || a.data != b.data || withTime && !a.snap.At.Equal(b.snap.At) {
		return false
	}
	a.snap.At, b.snap.At = time.Time{}, time.Time{}
	return reflect.DeepEqual(a.snap, b.snap)
}
