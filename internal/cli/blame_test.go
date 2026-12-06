package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Franklin-Osede/kube-time-machine/internal/delta"
	"github.com/Franklin-Osede/kube-time-machine/internal/storage"
	"github.com/Franklin-Osede/kube-time-machine/pkg/types"
)

// seedBlameStore returns an empty Local store and its directory. Index order
// follows the supplied timestamps, not call order.
func seedBlameStore(t *testing.T) (string, storage.Store) {
	t.Helper()
	dir := t.TempDir()
	s, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	return dir, s
}

func mustPutFull(t *testing.T, store storage.Store, ts time.Time, snap delta.Snapshot) types.SnapshotMeta {
	t.Helper()
	m, err := store.PutFull(context.Background(), ts, snap)
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}
	return m
}

func mustPutDelta(t *testing.T, store storage.Store, ts time.Time, prev types.SnapshotID, d delta.Delta) types.SnapshotMeta {
	t.Helper()
	m, err := store.PutDelta(context.Background(), ts, prev, d)
	if err != nil {
		t.Fatalf("PutDelta: %v", err)
	}
	return m
}

func TestComputeBlame_EmptyStore(t *testing.T) {
	_, store := seedBlameStore(t)
	entries, _, err := computeBlame(context.Background(), store, key("Deployment", "default", "api"))
	if err != nil {
		t.Fatalf("computeBlame: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("want no entries, got %v", entries)
	}
}

func TestComputeBlame_CreatedModifiedRemoved(t *testing.T) {
	_, store := seedBlameStore(t)
	ctx := context.Background()
	target := key("Deployment", "default", "api")

	// Snapshot 0: empty. Target not present.
	s0 := delta.Snapshot{}
	m0 := mustPutFull(t, store, at(2026, 5, 20, 10, 0), s0)

	// Snapshot 1: target appears.
	s1 := delta.Snapshot{target: delta.State("v1")}
	m1 := mustPutDelta(t, store, at(2026, 5, 20, 10, 1), m0.ID, delta.Compute(s0, s1))

	// Snapshot 2: target changes payload.
	s2 := delta.Snapshot{target: delta.State("v2")}
	m2 := mustPutDelta(t, store, at(2026, 5, 20, 10, 2), m1.ID, delta.Compute(s1, s2))

	// Snapshot 3: target unchanged (should NOT emit an entry).
	m3 := mustPutDelta(t, store, at(2026, 5, 20, 10, 3), m2.ID, delta.Compute(s2, s2))

	// Snapshot 4: target removed.
	s4 := delta.Snapshot{}
	m4 := mustPutDelta(t, store, at(2026, 5, 20, 10, 4), m3.ID, delta.Compute(s2, s4))

	entries, _, err := computeBlame(ctx, store, target)
	if err != nil {
		t.Fatalf("computeBlame: %v", err)
	}

	want := []struct {
		op blameOp
		id string
	}{
		{opCreated, string(m1.ID)},
		{opModified, string(m2.ID)},
		{opRemoved, string(m4.ID)},
	}
	if len(entries) != len(want) {
		t.Fatalf("want %d entries, got %d (%+v)", len(want), len(entries), entries)
	}
	for i, w := range want {
		if entries[i].Op != w.op {
			t.Errorf("entry %d op: want %s, got %s", i, w.op, entries[i].Op)
		}
		if string(entries[i].SnapshotID) != w.id {
			t.Errorf("entry %d snapshotID: want %s, got %s", i, w.id, entries[i].SnapshotID)
		}
	}
}

// TestComputeBlame_DetectsDeleteAtFullTick: a delete that lands on a full
// snapshot appears only as absence from the full, never as a removed entry,
// and computeBlame must still report it.
func TestComputeBlame_DetectsDeleteAtFullTick(t *testing.T) {
	_, store := seedBlameStore(t)
	ctx := context.Background()
	target := key("ConfigMap", "default", "cfg")

	s0 := delta.Snapshot{target: delta.State("c1")}
	m0 := mustPutFull(t, store, at(2026, 5, 20, 10, 0), s0)
	m1 := mustPutDelta(t, store, at(2026, 5, 20, 10, 1), m0.ID, delta.Compute(s0, s0)) // empty delta
	mustPutDelta(t, store, at(2026, 5, 20, 10, 2), m1.ID, delta.Compute(s0, s0))       // empty delta

	// The delete lands on a full snapshot.
	s3 := delta.Snapshot{} // target gone
	mFull := mustPutFull(t, store, at(2026, 5, 20, 10, 3), s3)

	entries, _, err := computeBlame(ctx, store, target)
	if err != nil {
		t.Fatalf("computeBlame: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 entries (CREATED + REMOVED), got %d: %+v", len(entries), entries)
	}
	if entries[0].Op != opCreated {
		t.Errorf("first entry: want CREATED, got %s", entries[0].Op)
	}
	if entries[1].Op != opRemoved {
		t.Errorf("second entry: want REMOVED, got %s", entries[1].Op)
	}
	if string(entries[1].SnapshotID) != string(mFull.ID) {
		t.Errorf("REMOVED should be attributed to the full snapshot %s, got %s", mFull.ID, entries[1].SnapshotID)
	}
}

func TestComputeBlame_TargetNeverPresent(t *testing.T) {
	_, store := seedBlameStore(t)
	ctx := context.Background()
	other := key("Deployment", "default", "other")
	mustPutFull(t, store, at(2026, 5, 20, 10, 0), delta.Snapshot{other: delta.State("v1")})

	entries, _, err := computeBlame(ctx, store, key("Deployment", "default", "missing"))
	if err != nil {
		t.Fatalf("computeBlame: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("want 0 entries for never-present target, got %v", entries)
	}
}

// TestComputeBlame_SkipsDeltaWithUnrelatedKind: with a ConfigMap-only delta
// between the full and the delta that adds the target, blame still reports
// one CREATED entry. It checks the result, not whether Get was skipped.
func TestComputeBlame_SkipsDeltaWithUnrelatedKind(t *testing.T) {
	_, store := seedBlameStore(t)
	ctx := context.Background()

	target := key("Deployment", "default", "api")
	cm := key("ConfigMap", "default", "cfg")

	s0 := delta.Snapshot{cm: delta.State("c1")}
	m0 := mustPutFull(t, store, at(2026, 5, 20, 10, 0), s0)

	s1 := delta.Snapshot{cm: delta.State("c2")}
	m1 := mustPutDelta(t, store, at(2026, 5, 20, 10, 1), m0.ID, delta.Compute(s0, s1))

	s2 := delta.Snapshot{cm: delta.State("c2"), target: delta.State("v1")}
	mustPutDelta(t, store, at(2026, 5, 20, 10, 2), m1.ID, delta.Compute(s1, s2))

	entries, _, err := computeBlame(ctx, store, target)
	if err != nil {
		t.Fatalf("computeBlame: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("want 1 entry (CREATED), got %d: %+v", len(entries), entries)
	}
	if entries[0].Op != opCreated {
		t.Errorf("want CREATED, got %s", entries[0].Op)
	}
}

func TestRunBlame_EmptyMessage(t *testing.T) {
	dir, _ := seedBlameStore(t)
	var buf bytes.Buffer
	if err := runBlame(&buf, dir, key("Deployment", "default", "api"), ""); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(buf.String(), "no history found") {
		t.Errorf("want 'no history found' message, got: %q", buf.String())
	}
}

func TestRunBlame_RendersTable(t *testing.T) {
	dir, store := seedBlameStore(t)
	target := key("Deployment", "default", "api")

	s0 := delta.Snapshot{}
	m0 := mustPutFull(t, store, at(2026, 5, 20, 10, 0), s0)
	s1 := delta.Snapshot{target: delta.State("v1")}
	mustPutDelta(t, store, at(2026, 5, 20, 10, 1), m0.ID, delta.Compute(s0, s1))

	var buf bytes.Buffer
	if err := runBlame(&buf, dir, target, ""); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"TIME", "OP", "SNAPSHOT", "CREATED"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in output:\n%s", want, out)
		}
	}
}

// TestRunBlame_NamespaceAppliedFromFlag: --namespace fills an empty target
// namespace.
func TestRunBlame_NamespaceAppliedFromFlag(t *testing.T) {
	dir, store := seedBlameStore(t)

	target := key("Deployment", "myns", "api")
	s0 := delta.Snapshot{}
	m0 := mustPutFull(t, store, at(2026, 5, 20, 10, 0), s0)
	s1 := delta.Snapshot{target: delta.State("v1")}
	mustPutDelta(t, store, at(2026, 5, 20, 10, 1), m0.ID, delta.Compute(s0, s1))

	var buf bytes.Buffer
	noNsTarget := delta.Key{Kind: "Deployment", Namespace: "", Name: "api"}
	if err := runBlame(&buf, dir, noNsTarget, "myns"); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(buf.String(), "CREATED") {
		t.Errorf("expected CREATED entry after namespace applied from flag, got:\n%s", buf.String())
	}
}

// TestComputeBlame_ManagersFromJSONPayload checks the MANAGERS column with a
// JSON payload carrying ktm.io/managers.
func TestComputeBlame_ManagersFromJSONPayload(t *testing.T) {
	_, store := seedBlameStore(t)
	ctx := context.Background()
	target := key("Deployment", "default", "api")

	payload := `{"metadata":{"name":"api","namespace":"default","annotations":{"ktm.io/managers":"helm,kubectl"}}}`

	s0 := delta.Snapshot{}
	m0 := mustPutFull(t, store, at(2026, 5, 20, 10, 0), s0)
	s1 := delta.Snapshot{target: delta.State(payload)}
	mustPutDelta(t, store, at(2026, 5, 20, 10, 1), m0.ID, delta.Compute(s0, s1))

	entries, _, err := computeBlame(ctx, store, target)
	if err != nil {
		t.Fatalf("computeBlame: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d: %+v", len(entries), entries)
	}
	if entries[0].Managers != "helm,kubectl" {
		t.Errorf("managers: want %q, got %q", "helm,kubectl", entries[0].Managers)
	}
}

// assertAgreesWithShow checks that every row's state is the state
// `ktm snapshot show` reconstructs for that snapshot: blame must never report
// a history the chain does not contain.
func assertAgreesWithShow(t *testing.T, store storage.Store, target delta.Key, entries []blameEntry) {
	t.Helper()
	for _, e := range entries {
		snap, err := reconstruct(context.Background(), store, e.SnapshotID)
		if err != nil {
			t.Fatalf("reconstruct %s: %v", e.SnapshotID, err)
		}
		if _, present := snap[target]; present == (e.Op == opRemoved) {
			t.Errorf("row %s %s disagrees with snapshot show (present=%v)", e.SnapshotID, e.Op, present)
		}
	}
}

func opsOf(entries []blameEntry) []string {
	var out []string
	for _, e := range entries {
		op := string(e.Op)
		if e.Uncertain {
			op += "?"
		}
		out = append(out, op+"@"+string(e.SnapshotID))
	}
	return out
}

// After a clock step back across a restart, the new run's first full sorts
// before the old run's last delta. Applying that delta onto the new full
// reported a state no snapshot has; each row must follow its own chain.
func TestComputeBlame_FollowsPrevIDAcrossClockStepBack(t *testing.T) {
	ctx := context.Background()
	target := key("Deployment", "default", "api")
	cm := key("ConfigMap", "default", "cfg")

	for _, tc := range []struct {
		name     string
		oldDelta delta.Delta
	}{
		{name: "quiet delta", oldDelta: delta.Delta{}},
		// A delta that touches only another kind used to be skipped outright.
		{name: "unrelated-kind delta", oldDelta: delta.Delta{Modified: map[delta.Key]delta.State{cm: []byte(`{"v":2}`)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store := seedBlameStore(t)
			oldFull := mustPutFull(t, store, at(2026, 5, 20, 10, 0), delta.Snapshot{target: []byte(`{"image":"v1"}`), cm: []byte(`{"v":1}`)})
			oldDelta := mustPutDelta(t, store, at(2026, 5, 20, 10, 30), oldFull.ID, tc.oldDelta)
			newFull := mustPutFull(t, store, at(2026, 5, 20, 10, 20), delta.Snapshot{target: []byte(`{"image":"v2"}`)})

			entries, skipped, err := computeBlame(ctx, store, target)
			if err != nil || len(skipped) > 0 {
				t.Fatalf("computeBlame: err=%v skipped=%v", err, skipped)
			}
			// The old delta follows its own full; the new full comes after
			// the old run, flagged because its clock went backwards.
			want := []string{
				"CREATED@" + string(oldFull.ID),
				"MODIFIED?@" + string(newFull.ID),
			}
			if got := opsOf(entries); strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("blame rows = %v, want %v (old delta %s)", got, want, oldDelta.ID)
			}
			assertAgreesWithShow(t, store, target, entries)
		})
	}
}

// One unreadable snapshot must not hide the rest of the timeline. It and the
// deltas built on it are reported as skipped, and runBlame fails after
// printing what it could read, so a script cannot take a partial timeline
// for a complete one.
func TestBlame_SkipsUnreadableSnapshots(t *testing.T) {
	ctx := context.Background()
	dir, store := seedBlameStore(t)
	target := key("Deployment", "default", "api")
	f1 := mustPutFull(t, store, at(2026, 5, 20, 10, 0), delta.Snapshot{target: []byte(`{"image":"v1"}`)})
	d1 := mustPutDelta(t, store, at(2026, 5, 20, 10, 5), f1.ID, delta.Delta{Modified: map[delta.Key]delta.State{target: []byte(`{"image":"v2"}`)}})
	d2 := mustPutDelta(t, store, at(2026, 5, 20, 10, 10), d1.ID, delta.Delta{})
	f2 := mustPutFull(t, store, at(2026, 5, 20, 10, 15), delta.Snapshot{target: []byte(`{"image":"v3"}`)})
	if err := os.WriteFile(filepath.Join(dir, "snapshots", string(d1.ID), "delta.json"), []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, skipped, err := computeBlame(ctx, store, target)
	if err != nil {
		t.Fatalf("computeBlame: %v", err)
	}
	if want := []string{"CREATED@" + string(f1.ID), "MODIFIED@" + string(f2.ID)}; strings.Join(opsOf(entries), " ") != strings.Join(want, " ") {
		t.Errorf("blame rows = %v, want %v", opsOf(entries), want)
	}
	if len(skipped) != 2 || skipped[0] != d1.ID || skipped[1] != d2.ID {
		t.Errorf("skipped = %v, want [%s %s]", skipped, d1.ID, d2.ID)
	}

	var buf bytes.Buffer
	err = runBlame(&buf, dir, target, "")
	if err == nil || !strings.Contains(err.Error(), string(d1.ID)) {
		t.Errorf("runBlame error = %v, want one naming the unreadable snapshot", err)
	}
	if !strings.Contains(buf.String(), string(f2.ID)) {
		t.Errorf("runBlame did not print the readable rows:\n%s", buf.String())
	}
}

// A delta's operation is judged against the snapshot it was built on. Here
// the full holds v1 and its delta, stamped a minute earlier by a clock that
// stepped back, changes it to v2: the target was created at the full and
// modified at the delta, whatever the timestamps say.
func TestComputeBlame_DeltaStampedBeforeItsBase(t *testing.T) {
	_, store := seedBlameStore(t)
	target := key("ConfigMap", "default", "cfg")
	full := mustPutFull(t, store, at(2026, 5, 20, 10, 1), delta.Snapshot{target: []byte(`{"v":"A"}`)})
	d := mustPutDelta(t, store, at(2026, 5, 20, 10, 0), full.ID, delta.Delta{Modified: map[delta.Key]delta.State{target: []byte(`{"v":"B"}`)}})

	entries, skipped, err := computeBlame(context.Background(), store, target)
	if err != nil || len(skipped) > 0 {
		t.Fatalf("computeBlame: err=%v skipped=%v", err, skipped)
	}
	want := []string{"CREATED@" + string(full.ID), "MODIFIED@" + string(d.ID)}
	if got := opsOf(entries); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("blame rows = %v, want %v", got, want)
	}
	assertAgreesWithShow(t, store, target, entries)
}

// A delta whose Kinds excludes the target still has to be readable: every
// later snapshot is built on it. Blame must report it, not walk past it to a
// clean exit while snapshot show fails on the same snapshots.
func TestBlame_ReportsUnreadableDeltaOfAnotherKind(t *testing.T) {
	dir, store := seedBlameStore(t)
	target := key("ConfigMap", "default", "cfg")
	dep := key("Deployment", "default", "api")
	f := mustPutFull(t, store, at(2026, 5, 20, 10, 0), delta.Snapshot{target: []byte(`{"v":1}`), dep: []byte(`{"image":"v1"}`)})
	depOnly := mustPutDelta(t, store, at(2026, 5, 20, 10, 5), f.ID, delta.Delta{Modified: map[delta.Key]delta.State{dep: []byte(`{"image":"v2"}`)}})
	later := mustPutDelta(t, store, at(2026, 5, 20, 10, 10), depOnly.ID, delta.Delta{Modified: map[delta.Key]delta.State{target: []byte(`{"v":2}`)}})
	if err := os.WriteFile(filepath.Join(dir, "snapshots", string(depOnly.ID), "delta.json"), []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reconstruct(context.Background(), store, later.ID); err == nil {
		t.Fatal("test is invalid: snapshot show can reconstruct past the damaged delta")
	}

	_, skipped, err := computeBlame(context.Background(), store, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 2 || skipped[0] != depOnly.ID || skipped[1] != later.ID {
		t.Fatalf("skipped = %v, want [%s %s]", skipped, depOnly.ID, later.ID)
	}
	if err := runBlame(&bytes.Buffer{}, dir, target, ""); err == nil {
		t.Fatal("runBlame exited cleanly past an unreadable delta")
	}
}
