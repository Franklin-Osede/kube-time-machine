package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Franklin-Osede/kube-time-machine/internal/delta"
	"github.com/Franklin-Osede/kube-time-machine/internal/storage"
	"github.com/Franklin-Osede/kube-time-machine/pkg/types"
)

// newStore opens a Local store in a fresh t.TempDir().
func newStore(t *testing.T) *storage.Local {
	t.Helper()
	s, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	return s
}

func key(kind, ns, name string) delta.Key {
	return delta.Key{Kind: kind, Namespace: ns, Name: name}
}

// at returns a deterministic UTC timestamp so test IDs are predictable.
func at(year, month, day, hour, minute, second, millis int) time.Time {
	return time.Date(year, time.Month(month), day, hour, minute, second,
		millis*int(time.Millisecond), time.UTC)
}

func TestEmptyStore_ListIsEmpty(t *testing.T) {
	s := newStore(t)
	got, err := s.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected empty list, got %v", got)
	}
}

func TestWriterLock_RejectsSecondWriterButAllowsReaders(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	first, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal first: %v", err)
	}
	defer first.Close()
	if _, err := first.PutFull(ctx, at(2026, 5, 20, 10, 0, 0, 0), delta.Snapshot{}); err != nil {
		t.Fatalf("PutFull: %v", err)
	}

	// Readers take no lock, so the CLI can inspect history while the agent
	// runs.
	reader, err := storage.OpenForRead(root)
	if err != nil {
		t.Fatalf("OpenForRead while writer active: %v", err)
	}
	if _, err := reader.List(ctx); err != nil {
		t.Fatalf("reader List while writer active: %v", err)
	}

	// Give a second writer something to repair: without the lock it would
	// rebuild index.json before noticing the first writer.
	if err := os.Remove(filepath.Join(root, "index.json")); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, root)
	if second, err := storage.NewLocal(root); err == nil {
		_ = second.Close()
		t.Fatal("second writer opened a store whose lock is held")
	}
	if got := snapshotTree(t, root); !reflect.DeepEqual(before, got) {
		t.Errorf("rejected second writer modified the store.\nbefore: %v\nafter:  %v", before, got)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close first writer: %v", err)
	}
	second, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("second writer did not open after the first released the lock: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("Close second writer: %v", err)
	}
}

func TestPutFull_RoundTrip(t *testing.T) {
	s := newStore(t)
	snap := delta.Snapshot{
		key("Deployment", "default", "api"): delta.State("payload-api-v1"),
		key("ConfigMap", "default", "cfg"):  delta.State("payload-cfg-v1"),
	}

	meta, err := s.PutFull(context.Background(), at(2026, 5, 18, 14, 5, 30, 123), snap)
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}
	if meta.Kind != types.KindFull {
		t.Errorf("kind: want full, got %q", meta.Kind)
	}
	if meta.PrevID != "" {
		t.Errorf("PrevID should be empty for full snapshots, got %q", meta.PrevID)
	}

	loaded, err := s.Get(context.Background(), meta.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(loaded.Full, snap) {
		t.Errorf("full payload mismatch:\nwant %v\ngot  %v", snap, loaded.Full)
	}
}

func TestPutDelta_RoundTrip(t *testing.T) {
	s := newStore(t)

	full, err := s.PutFull(context.Background(), at(2026, 5, 18, 14, 0, 0, 0), delta.Snapshot{
		key("Deployment", "default", "api"): delta.State("v1"),
	})
	if err != nil {
		t.Fatalf("seed PutFull: %v", err)
	}

	d := delta.Delta{
		Added: map[delta.Key]delta.State{
			key("Service", "default", "svc"): delta.State("s1"),
		},
		Modified: map[delta.Key]delta.State{
			key("Deployment", "default", "api"): delta.State("v2"),
		},
		Removed: map[delta.Key]struct{}{
			key("ConfigMap", "default", "cfg"): {},
		},
	}

	meta, err := s.PutDelta(context.Background(), at(2026, 5, 18, 14, 5, 0, 0), full.ID, d)
	if err != nil {
		t.Fatalf("PutDelta: %v", err)
	}
	if meta.Kind != types.KindDelta {
		t.Errorf("kind: want delta, got %q", meta.Kind)
	}
	if meta.PrevID != full.ID {
		t.Errorf("PrevID: want %q, got %q", full.ID, meta.PrevID)
	}

	loaded, err := s.Get(context.Background(), meta.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(loaded.Delta, d) {
		t.Errorf("delta payload mismatch:\nwant %+v\ngot  %+v", d, loaded.Delta)
	}
}

func TestPutFull_RejectsMillisecondIDCollisionWithoutOverwrite(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	ts := at(2026, 5, 18, 14, 5, 30, 123)
	first := delta.Snapshot{key("Deployment", "default", "api"): delta.State("v1")}
	second := delta.Snapshot{key("Deployment", "default", "api"): delta.State("v2")}

	meta, err := s.PutFull(ctx, ts, first)
	if err != nil {
		t.Fatalf("first PutFull: %v", err)
	}
	if _, err := s.PutFull(ctx, ts.Add(500*time.Microsecond), second); err == nil {
		t.Fatal("second PutFull in the same millisecond should report an ID collision")
	}

	loaded, err := s.Get(ctx, meta.ID)
	if err != nil {
		t.Fatalf("Get original snapshot: %v", err)
	}
	if !reflect.DeepEqual(loaded.Full, first) {
		t.Fatalf("collision overwrote original payload: want %q, got %q", first, loaded.Full)
	}
	metas, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 1 {
		t.Fatalf("collision added an index entry: got %d entries", len(metas))
	}
}

func TestList_OrdersByTimestampAscending(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	// Put out of order; List should return ascending.
	mB, _ := s.PutFull(ctx, at(2026, 5, 18, 14, 5, 0, 0), delta.Snapshot{})
	mA, _ := s.PutFull(ctx, at(2026, 5, 18, 14, 0, 0, 0), delta.Snapshot{})
	mC, _ := s.PutFull(ctx, at(2026, 5, 18, 14, 10, 0, 0), delta.Snapshot{})

	got, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	want := []types.SnapshotID{mA.ID, mB.ID, mC.ID}
	if len(got) != len(want) {
		t.Fatalf("len: want %d, got %d (%v)", len(want), len(got), got)
	}
	for i, m := range got {
		if m.ID != want[i] {
			t.Errorf("position %d: want %q, got %q", i, want[i], m.ID)
		}
	}
}

func TestList_ReturnsCopy(t *testing.T) {
	s := newStore(t)
	_, _ = s.PutFull(context.Background(), at(2026, 5, 18, 14, 0, 0, 0), delta.Snapshot{})

	first, _ := s.List(context.Background())
	first[0].ID = "MUTATED"

	second, _ := s.List(context.Background())
	if second[0].ID == "MUTATED" {
		t.Errorf("List returned the internal slice; mutations leaked back")
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	s1, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal #1: %v", err)
	}
	snap := delta.Snapshot{key("Deployment", "default", "api"): delta.State("v1")}
	meta, err := s1.PutFull(ctx, at(2026, 5, 18, 14, 0, 0, 0), snap)
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}

	// Simulate a restart: the first writer releases the lock.
	if err := s1.Close(); err != nil {
		t.Fatalf("close first writer: %v", err)
	}
	s2, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal #2: %v", err)
	}

	list, err := s2.List(ctx)
	if err != nil {
		t.Fatalf("List on reopened store: %v", err)
	}
	if len(list) != 1 || list[0].ID != meta.ID {
		t.Errorf("reopened List: want [%s], got %v", meta.ID, list)
	}

	loaded, err := s2.Get(ctx, meta.ID)
	if err != nil {
		t.Fatalf("Get on reopened store: %v", err)
	}
	if !reflect.DeepEqual(loaded.Full, snap) {
		t.Errorf("payload mismatch after reopen:\nwant %v\ngot  %v", snap, loaded.Full)
	}
}

// TestRebuildsIndexWhenMissing checks ADR-0004: with index.json deleted,
// reopening rebuilds it from meta.json in timestamp order and re-persists it.
func TestRebuildsIndexWhenMissing(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	s1, _ := storage.NewLocal(root)
	snap := delta.Snapshot{key("Deployment", "default", "api"): delta.State("v1")}
	// Put two out of order so the rebuild's sort is actually tested.
	mB, _ := s1.PutFull(ctx, at(2026, 5, 18, 14, 5, 0, 0), snap)
	mA, _ := s1.PutFull(ctx, at(2026, 5, 18, 14, 0, 0, 0), snap)

	if err := os.Remove(filepath.Join(root, "index.json")); err != nil {
		t.Fatalf("remove index: %v", err)
	}

	// Simulate a restart: the first writer releases the lock.
	if err := s1.Close(); err != nil {
		t.Fatalf("close first writer: %v", err)
	}
	s2, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal after index removal: %v", err)
	}

	// Get still works (per-snapshot meta is the source of truth).
	loaded, err := s2.Get(ctx, mA.ID)
	if err != nil {
		t.Fatalf("Get after index removal: %v", err)
	}
	if !reflect.DeepEqual(loaded.Full, snap) {
		t.Errorf("payload mismatch after index removal:\nwant %v\ngot  %v", snap, loaded.Full)
	}

	// List is now rebuilt from disk, in timestamp order.
	got, _ := s2.List(ctx)
	want := []types.SnapshotID{mA.ID, mB.ID}
	if len(got) != len(want) {
		t.Fatalf("rebuilt List len: want %d, got %d (%v)", len(want), len(got), got)
	}
	for i, m := range got {
		if m.ID != want[i] {
			t.Errorf("rebuilt List position %d: want %q, got %q", i, want[i], m.ID)
		}
	}

	// index.json was re-persisted: a third open finds it without rescanning.
	if _, err := os.Stat(filepath.Join(root, "index.json")); err != nil {
		t.Errorf("index.json not re-persisted after rebuild: %v", err)
	}
}

// TestRebuildsIndexWhenCorrupt checks that a corrupt index.json is rebuilt
// and re-persisted instead of failing NewLocal.
func TestRebuildsIndexWhenCorrupt(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	s1, _ := storage.NewLocal(root)
	snap := delta.Snapshot{key("Deployment", "default", "api"): delta.State("v1")}
	m, _ := s1.PutFull(ctx, at(2026, 5, 18, 14, 0, 0, 0), snap)

	if err := os.WriteFile(filepath.Join(root, "index.json"), []byte("{not valid json"), 0o644); err != nil {
		t.Fatalf("corrupt index: %v", err)
	}

	// Simulate a restart: the first writer releases the lock.
	if err := s1.Close(); err != nil {
		t.Fatalf("close first writer: %v", err)
	}
	s2, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal with a corrupt index should recover, got: %v", err)
	}
	got, _ := s2.List(ctx)
	if len(got) != 1 || got[0].ID != m.ID {
		t.Fatalf("rebuilt List after corruption: want [%s], got %v", m.ID, got)
	}

	// The corrupt cache was healed: a third open reads a valid index.json.
	if err := s2.Close(); err != nil {
		t.Fatalf("close second writer: %v", err)
	}
	s3, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal #3 after repair: %v", err)
	}
	if got3, _ := s3.List(ctx); len(got3) != 1 {
		t.Errorf("index.json not repaired; third open got %v", got3)
	}
}

func TestGet_UnknownIDReturnsError(t *testing.T) {
	s := newStore(t)
	_, err := s.Get(context.Background(), types.SnapshotID("does-not-exist"))
	if err == nil {
		t.Fatal("expected error for unknown ID, got nil")
	}
}

func TestSnapshotIDRejectsPathTraversal(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	for _, id := range []types.SnapshotID{"", ".", "..", "../outside", `..\outside`, "/tmp/outside"} {
		if _, err := s.Get(ctx, id); err == nil {
			t.Errorf("Get(%q): expected invalid ID error", id)
		}
		if err := s.Delete(ctx, id); err == nil {
			t.Errorf("Delete(%q): expected invalid ID error", id)
		}
	}
}

func TestSnapshotFilesArePrivate(t *testing.T) {
	s := newStore(t)
	meta, err := s.PutFull(context.Background(), at(2026, 1, 1, 0, 0, 0, 0), delta.Snapshot{})
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}

	checks := map[string]os.FileMode{
		filepath.Join(s.Root(), "snapshots"):                               0o700,
		filepath.Join(s.Root(), "snapshots", string(meta.ID)):              0o700,
		filepath.Join(s.Root(), "snapshots", string(meta.ID), "meta.json"): 0o600,
		filepath.Join(s.Root(), "snapshots", string(meta.ID), "full.json"): 0o600,
		filepath.Join(s.Root(), "index.json"):                              0o600,
	}
	for path, want := range checks {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("mode %s = %o, want %o", path, got, want)
		}
	}
}

// TestRebuildSkipsMetaWithoutPayload ensures a crash mid-write that left
// meta.json but no payload does not pollute the rebuilt index.
func TestRebuildSkipsMetaWithoutPayload(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	s1, _ := storage.NewLocal(root)
	snap := delta.Snapshot{key("Deployment", "default", "api"): delta.State("v1")}
	good, _ := s1.PutFull(ctx, at(2026, 5, 18, 14, 0, 0, 0), snap)

	// Simulate a crash after meta was written but before payload landed.
	badDir := filepath.Join(root, "snapshots", "20260518T140500000Z")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatalf("mkdir bad snapshot: %v", err)
	}
	badMeta := types.SnapshotMeta{
		ID:        types.SnapshotID("20260518T140500000Z"),
		Kind:      types.KindFull,
		Timestamp: at(2026, 5, 18, 14, 5, 0, 0),
	}
	metaBytes, _ := json.Marshal(badMeta)
	if err := os.WriteFile(filepath.Join(badDir, "meta.json"), metaBytes, 0o644); err != nil {
		t.Fatalf("write orphan meta: %v", err)
	}

	if err := os.Remove(filepath.Join(root, "index.json")); err != nil {
		t.Fatalf("remove index: %v", err)
	}

	// Simulate a restart: the first writer releases the lock.
	if err := s1.Close(); err != nil {
		t.Fatalf("close first writer: %v", err)
	}
	s2, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal after orphan meta: %v", err)
	}
	got, _ := s2.List(ctx)
	if len(got) != 1 || got[0].ID != good.ID {
		t.Fatalf("rebuilt List: want only [%s], got %v", good.ID, got)
	}
}

func TestDelete_RemovesFromIndexAndDisk(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	snap := delta.Snapshot{key("Pod", "default", "p"): delta.State("s")}
	meta, err := s.PutFull(ctx, at(2026, 1, 1, 0, 0, 0, 0), snap)
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}

	if err := s.Delete(ctx, meta.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Index must not contain the deleted entry.
	metas, _ := s.List(ctx)
	for _, m := range metas {
		if m.ID == meta.ID {
			t.Errorf("deleted snapshot still appears in index: %s", meta.ID)
		}
	}

	// Directory must be gone.
	dir := filepath.Join(s.Root(), "snapshots", string(meta.ID))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("snapshot directory still exists after delete: %s", dir)
	}
}

func TestDelete_Idempotent(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	meta, _ := s.PutFull(ctx, at(2026, 1, 1, 0, 0, 0, 0), delta.Snapshot{})
	if err := s.Delete(ctx, meta.ID); err != nil {
		t.Fatalf("first Delete: %v", err)
	}
	if err := s.Delete(ctx, meta.ID); err != nil {
		t.Errorf("second Delete (idempotent) returned error: %v", err)
	}
}

func TestDelete_NonExistentID(t *testing.T) {
	s := newStore(t)
	if err := s.Delete(context.Background(), types.SnapshotID("doesnotexist")); err != nil {
		t.Errorf("Delete of non-existent ID returned error: %v", err)
	}
}

func TestDelete_PreservesOtherSnapshots(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	m0, _ := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{})
	m1, _ := s.PutFull(ctx, at(2026, 1, 1, 11, 0, 0, 0), delta.Snapshot{})
	m2, _ := s.PutFull(ctx, at(2026, 1, 1, 12, 0, 0, 0), delta.Snapshot{})

	if err := s.Delete(ctx, m1.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	metas, _ := s.List(ctx)
	ids := make(map[types.SnapshotID]bool)
	for _, m := range metas {
		ids[m.ID] = true
	}
	if !ids[m0.ID] {
		t.Error("m0 should still be present after deleting m1")
	}
	if ids[m1.ID] {
		t.Error("m1 should be absent after delete")
	}
	if !ids[m2.ID] {
		t.Error("m2 should still be present after deleting m1")
	}
}

func TestDelete_IndexPersistedAfterDelete(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	s, _ := storage.NewLocal(root)
	m0, _ := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{})
	m1, _ := s.PutFull(ctx, at(2026, 1, 1, 11, 0, 0, 0), delta.Snapshot{})

	if err := s.Delete(ctx, m0.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Re-open the store: the deleted entry must not reappear.
	// Simulate a restart: the first writer releases the lock.
	if err := s.Close(); err != nil {
		t.Fatalf("close first writer: %v", err)
	}
	s2, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("reopen NewLocal: %v", err)
	}
	metas, _ := s2.List(ctx)
	if len(metas) != 1 || metas[0].ID != m1.ID {
		t.Errorf("after reopen: expected only m1 in index, got %v", metas)
	}
}

func TestDelete_IndexWriteFailureRestoresSnapshot(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	meta, err := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{})
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}

	indexPath := filepath.Join(root, "index.json")
	if err := os.Remove(indexPath); err != nil {
		t.Fatalf("remove index: %v", err)
	}
	if err := os.Mkdir(indexPath, 0o700); err != nil {
		t.Fatalf("replace index with directory: %v", err)
	}

	if err := s.Delete(ctx, meta.ID); err == nil {
		t.Fatal("Delete: expected index write error")
	}
	if _, err := s.Get(ctx, meta.ID); err != nil {
		t.Fatalf("snapshot was not restored after failed delete: %v", err)
	}
	metas, _ := s.List(ctx)
	if len(metas) != 1 || metas[0].ID != meta.ID {
		t.Fatalf("in-memory index changed after failed delete: %v", metas)
	}
}

func TestDelete_CrashAfterStagingReconcilesIndex(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	deleted, _ := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{})
	kept, _ := s.PutFull(ctx, at(2026, 1, 1, 11, 0, 0, 0), delta.Snapshot{})

	dir := filepath.Join(root, "snapshots", string(deleted.ID))
	deletingDir := filepath.Join(root, ".deleting")
	if err := os.Mkdir(deletingDir, 0o700); err != nil {
		t.Fatalf("create deletion staging directory: %v", err)
	}
	if err := os.Rename(dir, filepath.Join(deletingDir, string(deleted.ID))); err != nil {
		t.Fatalf("simulate crash after staging delete: %v", err)
	}

	// Simulate a restart: the first writer releases the lock.
	if err := s.Close(); err != nil {
		t.Fatalf("close first writer: %v", err)
	}
	reopened, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal after staged delete: %v", err)
	}
	metas, err := reopened.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != kept.ID {
		t.Fatalf("rebuilt index: want only %s, got %v", kept.ID, metas)
	}
	// Completing the deletion is the writer's job, tombstone included.
	if _, err := os.Stat(filepath.Join(deletingDir, string(deleted.ID))); !os.IsNotExist(err) {
		t.Errorf("writer left the tombstone after reconciling: %v", err)
	}
}

// stageBehindStore moves a snapshot directory into .deleting/ without the
// store's knowledge: the state a running writer is left in when Delete's
// index write fails and the rename back fails too.
func stageBehindStore(t *testing.T, root string, id types.SnapshotID) string {
	t.Helper()
	deletingDir := filepath.Join(root, ".deleting")
	if err := os.MkdirAll(deletingDir, 0o700); err != nil {
		t.Fatalf("create deletion staging directory: %v", err)
	}
	tombstone := filepath.Join(deletingDir, string(id))
	if err := os.Rename(filepath.Join(root, "snapshots", string(id)), tombstone); err != nil {
		t.Fatalf("stage deletion: %v", err)
	}
	return tombstone
}

func reopenWriter(t *testing.T, s *storage.Local, root string) *storage.Local {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	r, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func onlyID(t *testing.T, s *storage.Local, want types.SnapshotID) {
	t.Helper()
	metas, err := s.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != want {
		t.Fatalf("index: want only %s, got %v", want, metas)
	}
}

// A retried Delete of an already-staged snapshot must commit the staged
// deletion, not destroy the tombstone and then fail on the missing directory.
func TestDelete_RetryOfStagedDeletionCommits(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	staged, _ := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{})
	kept, _ := s.PutFull(ctx, at(2026, 1, 1, 11, 0, 0, 0), delta.Snapshot{})
	tombstone := stageBehindStore(t, root, staged.ID)

	err = s.Delete(ctx, staged.ID)
	if err != nil {
		if _, statErr := os.Stat(tombstone); statErr != nil {
			t.Fatalf("Delete failed (%v) and destroyed the tombstone: %v", err, statErr)
		}
		t.Fatalf("Delete of a staged snapshot: %v", err)
	}
	onlyID(t, s, kept.ID)
	if _, err := os.Stat(tombstone); !os.IsNotExist(err) {
		t.Errorf("tombstone not cleared after commit: %v", err)
	}
	onlyID(t, reopenWriter(t, s, root), kept.ID)
}

// An index entry whose directory and tombstone are both gone has nothing
// left to stage; Delete must still be able to drop it.
func TestDelete_IndexEntryWithoutDataIsDropped(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	lost, _ := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{})
	kept, _ := s.PutFull(ctx, at(2026, 1, 1, 11, 0, 0, 0), delta.Snapshot{})
	if err := os.RemoveAll(filepath.Join(root, "snapshots", string(lost.ID))); err != nil {
		t.Fatalf("remove snapshot directory: %v", err)
	}

	if err := s.Delete(ctx, lost.ID); err != nil {
		t.Fatalf("Delete of an entry with no data: %v", err)
	}
	onlyID(t, s, kept.ID)
	onlyID(t, reopenWriter(t, s, root), kept.ID)
}

// If the index write fails while committing an already-staged deletion, the
// tombstone is the only record that the deletion was intended. It must
// survive so that the next open completes the deletion.
func TestDelete_RetryIndexFailureKeepsTombstone(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	staged, _ := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{})
	kept, _ := s.PutFull(ctx, at(2026, 1, 1, 11, 0, 0, 0), delta.Snapshot{})
	tombstone := stageBehindStore(t, root, staged.ID)

	indexPath := filepath.Join(root, "index.json")
	if err := os.Remove(indexPath); err != nil {
		t.Fatalf("remove index: %v", err)
	}
	if err := os.Mkdir(indexPath, 0o700); err != nil {
		t.Fatalf("replace index with directory: %v", err)
	}
	if err := s.Delete(ctx, staged.ID); err == nil {
		t.Fatal("Delete: expected index write error")
	}
	if _, err := os.Stat(tombstone); err != nil {
		t.Fatalf("tombstone lost after failed commit: %v", err)
	}

	if err := os.Remove(indexPath); err != nil {
		t.Fatalf("restore index path: %v", err)
	}
	onlyID(t, reopenWriter(t, s, root), kept.ID)
}

func TestKindsPopulatedOnPutFull(t *testing.T) {
	s := newStore(t)
	snap := delta.Snapshot{
		key("Deployment", "default", "api"): delta.State("v1"),
		key("ConfigMap", "default", "cfg"):  delta.State("c1"),
	}
	meta, err := s.PutFull(context.Background(), at(2026, 5, 18, 14, 0, 0, 0), snap)
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}
	want := []string{"ConfigMap", "Deployment"} // sorted
	if !reflect.DeepEqual(meta.Kinds, want) {
		t.Errorf("Kinds: want %v, got %v", want, meta.Kinds)
	}
}

func TestKindsPopulatedOnPutDelta(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()

	full, _ := s.PutFull(ctx, at(2026, 5, 18, 14, 0, 0, 0), delta.Snapshot{})
	d := delta.Delta{
		Added:    map[delta.Key]delta.State{key("Service", "default", "svc"): delta.State("s1")},
		Modified: map[delta.Key]delta.State{key("Deployment", "default", "api"): delta.State("v2")},
		Removed:  map[delta.Key]struct{}{key("ConfigMap", "default", "cfg"): {}},
	}
	meta, err := s.PutDelta(ctx, at(2026, 5, 18, 14, 5, 0, 0), full.ID, d)
	if err != nil {
		t.Fatalf("PutDelta: %v", err)
	}
	want := []string{"ConfigMap", "Deployment", "Service"} // sorted, de-duped
	if !reflect.DeepEqual(meta.Kinds, want) {
		t.Errorf("Kinds: want %v, got %v", want, meta.Kinds)
	}
}

// TestPutFull_OrphanCleanedUpOnIndexFailure: when the index write fails,
// PutFull removes the snapshot directory and leaves the in-memory index
// unchanged.
func TestPutFull_OrphanCleanedUpOnIndexFailure(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	s, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	first, err := s.PutFull(ctx, at(2026, 1, 1, 10, 0, 0, 0), delta.Snapshot{
		key("Deployment", "default", "api"): delta.State("v1"),
	})
	if err != nil {
		t.Fatalf("seed PutFull: %v", err)
	}

	// A directory at index.json makes the index rename fail.
	indexPath := filepath.Join(root, "index.json")
	if err := os.Remove(indexPath); err != nil {
		t.Fatalf("remove index.json: %v", err)
	}
	if err := os.MkdirAll(indexPath, 0o755); err != nil {
		t.Fatalf("mkdir index.json: %v", err)
	}

	const wantOrphanID = "20260101T110000000Z"
	_, putErr := s.PutFull(ctx, at(2026, 1, 1, 11, 0, 0, 0), delta.Snapshot{})
	if putErr == nil {
		t.Fatal("expected PutFull to return an error when index write fails")
	}

	orphanDir := filepath.Join(root, "snapshots", wantOrphanID)
	if _, statErr := os.Stat(orphanDir); !os.IsNotExist(statErr) {
		t.Errorf("orphan snapshot directory must be cleaned up after appendIndex failure: %s", orphanDir)
	}

	metas, _ := s.List(ctx)
	if len(metas) != 1 || metas[0].ID != first.ID {
		t.Errorf("after failed appendIndex, List: want [%s], got %v", first.ID, metas)
	}
}

// TestSerializationIsDeterministic: two equal snapshots must produce
// byte-identical payload files.
func TestSerializationIsDeterministic(t *testing.T) {
	ts := at(2026, 5, 18, 14, 0, 0, 0)
	snap := delta.Snapshot{
		key("ConfigMap", "default", "cfg"):  delta.State("c1"),
		key("Deployment", "default", "api"): delta.State("v1"),
		key("Service", "default", "svc"):    delta.State("s1"),
	}

	rootA := t.TempDir()
	sA, _ := storage.NewLocal(rootA)
	metaA, _ := sA.PutFull(context.Background(), ts, snap)

	rootB := t.TempDir()
	sB, _ := storage.NewLocal(rootB)
	metaB, _ := sB.PutFull(context.Background(), ts, snap)

	if metaA.ID != metaB.ID {
		t.Fatalf("same timestamp should yield same ID: %q vs %q", metaA.ID, metaB.ID)
	}
	bytesA, _ := os.ReadFile(filepath.Join(rootA, "snapshots", string(metaA.ID), "full.json"))
	bytesB, _ := os.ReadFile(filepath.Join(rootB, "snapshots", string(metaB.ID), "full.json"))
	if string(bytesA) != string(bytesB) {
		t.Errorf("payload bytes differ for equal snapshots:\nA:\n%s\nB:\n%s", bytesA, bytesB)
	}
}

// snapshotTree fingerprints every path and file mtime/size under root, so a
// test can assert that opening a store changed nothing on disk.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = fmt.Sprintf("dir=%t size=%d mtime=%d", fi.IsDir(), fi.Size(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

// TestOpenForReadNeverWrites: a read-only open must not rewrite index.json or
// clear a tombstone, because the CLI takes no lock and the tombstone may
// belong to a deletion the agent has staged but not committed.
func TestOpenForReadNeverWrites(t *testing.T) {
	ctx := context.Background()

	t.Run("with a staged tombstone present", func(t *testing.T) {
		root := t.TempDir()
		w, err := storage.NewLocal(root)
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		m, err := w.PutFull(ctx, at(2026, 5, 20, 10, 0, 0, 0), delta.Snapshot{})
		if err != nil {
			t.Fatalf("PutFull: %v", err)
		}
		// A crash mid-Delete: staged under .deleting/, still in the index.
		deleting := filepath.Join(root, ".deleting")
		if err := os.MkdirAll(deleting, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, "snapshots", string(m.ID)), filepath.Join(deleting, string(m.ID))); err != nil {
			t.Fatal(err)
		}

		before := snapshotTree(t, root)
		r, err := storage.OpenForRead(root)
		if err != nil {
			t.Fatalf("OpenForRead: %v", err)
		}
		if got := snapshotTree(t, root); !reflect.DeepEqual(before, got) {
			t.Errorf("OpenForRead mutated the store.\nbefore: %v\nafter:  %v", before, got)
		}
		// It sees the reconciled view without persisting it.
		list, err := r.List(ctx)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list) != 0 {
			t.Errorf("staged deletion should be filtered from the read view, got %d entries", len(list))
		}
		// The tombstone must survive, so the writer can still recover.
		if _, err := os.Stat(filepath.Join(deleting, string(m.ID))); err != nil {
			t.Errorf("OpenForRead removed the staged tombstone: %v", err)
		}
	})

	t.Run("with a missing index", func(t *testing.T) {
		root := t.TempDir()
		w, err := storage.NewLocal(root)
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		if _, err := w.PutFull(ctx, at(2026, 5, 20, 10, 0, 0, 0), delta.Snapshot{}); err != nil {
			t.Fatalf("PutFull: %v", err)
		}
		if err := os.Remove(filepath.Join(root, "index.json")); err != nil {
			t.Fatal(err)
		}

		before := snapshotTree(t, root)
		r, err := storage.OpenForRead(root)
		if err != nil {
			t.Fatalf("OpenForRead: %v", err)
		}
		if got := snapshotTree(t, root); !reflect.DeepEqual(before, got) {
			t.Error("OpenForRead re-persisted a rebuilt index instead of rebuilding in memory")
		}
		list, err := r.List(ctx)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list) != 1 {
			t.Errorf("rebuilt read view should list 1 snapshot, got %d", len(list))
		}
	})
}

// TestReadOnlyStoreRefusesWrites: opening read-only must make a write
// unreachable, not merely unlikely.
func TestReadOnlyStoreRefusesWrites(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := storage.NewLocal(root); err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	r, err := storage.OpenForRead(root)
	if err != nil {
		t.Fatalf("OpenForRead: %v", err)
	}
	if _, err := r.PutFull(ctx, at(2026, 5, 20, 10, 0, 0, 0), delta.Snapshot{}); !errors.Is(err, storage.ErrReadOnly) {
		t.Errorf("PutFull on a read-only store: got %v, want storage.ErrReadOnly", err)
	}
	if _, err := r.PutDelta(ctx, at(2026, 5, 20, 10, 0, 1, 0), "x", delta.Delta{}); !errors.Is(err, storage.ErrReadOnly) {
		t.Errorf("PutDelta on a read-only store: got %v, want storage.ErrReadOnly", err)
	}
	if err := r.Delete(ctx, "20260520T100000000Z"); !errors.Is(err, storage.ErrReadOnly) {
		t.Errorf("Delete on a read-only store: got %v, want storage.ErrReadOnly", err)
	}
	if err := r.AcquireWriterLock(); !errors.Is(err, storage.ErrReadOnly) {
		t.Errorf("AcquireWriterLock on a read-only store: got %v, want storage.ErrReadOnly", err)
	}
}

func writeFormat(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "format.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFormatVersion(t *testing.T, root string) int {
	t.Helper()
	var m struct {
		Version int `json:"version"`
	}
	b, err := os.ReadFile(filepath.Join(root, "format.json"))
	if err != nil {
		t.Fatalf("read format.json: %v", err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse format.json: %v", err)
	}
	return m.Version
}

func TestNewLocal_WritesFormatMarker(t *testing.T) {
	root := t.TempDir()
	if _, err := storage.NewLocal(root); err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if got := readFormatVersion(t, root); got != storage.FormatVersion {
		t.Errorf("format.json version = %d, want %d", got, storage.FormatVersion)
	}
}

// Stores written before the marker existed are format 1. The writer adopts
// them by adding the marker; their history must survive.
func TestNewLocal_AdoptsStoreWithoutMarker(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	w, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	m, err := w.PutFull(ctx, at(2026, 5, 20, 10, 0, 0, 0), delta.Snapshot{})
	if err != nil {
		t.Fatalf("PutFull: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "format.json")); err != nil {
		t.Fatal(err)
	}

	// Simulate a restart: the first writer releases the lock.
	if err := w.Close(); err != nil {
		t.Fatalf("close first writer: %v", err)
	}
	w2, err := storage.NewLocal(root)
	if err != nil {
		t.Fatalf("reopen store without marker: %v", err)
	}
	// 1, not FormatVersion: the data predates the marker.
	if got := readFormatVersion(t, root); got != 1 {
		t.Errorf("format.json version = %d, want 1", got)
	}
	list, err := w2.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != m.ID {
		t.Errorf("history lost on adoption: %v", list)
	}
}

func TestOpenForRead_StoreWithoutMarkerIsFormat1(t *testing.T) {
	root := t.TempDir()
	if _, err := storage.NewLocal(root); err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "format.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.OpenForRead(root); err != nil {
		t.Fatalf("OpenForRead: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "format.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("OpenForRead created format.json (stat err = %v); it must never write", err)
	}
}

// A newer store must be refused before NewLocal repairs anything: rebuilding
// its index with this build's layout would corrupt it.
func TestNewerFormatIsRefusedUntouched(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(string) (*storage.Local, error)
	}{
		{"NewLocal", storage.NewLocal},
		{"OpenForRead", storage.OpenForRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFormat(t, root, fmt.Sprintf(`{"version": %d}`, storage.FormatVersion+1))
			// No snapshots/ and no index: NewLocal would otherwise create
			// the one and rebuild the other.
			before := snapshotTree(t, root)

			_, err := tc.open(root)
			if !errors.Is(err, storage.ErrUnsupportedFormat) {
				t.Fatalf("err = %v, want ErrUnsupportedFormat", err)
			}
			got := snapshotTree(t, root)
			// The writer lock is taken before the format check; its file holds
			// no data, and creating it bumps the root's mtime.
			delete(got, ".writer.lock")
			delete(got, ".")
			delete(before, ".")
			if !reflect.DeepEqual(before, got) {
				t.Errorf("refused store was modified.\nbefore: %v\nafter:  %v", before, got)
			}
		})
	}
}

func TestInvalidFormatMarkerIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"garbage", "not json"},
		{"missing version", "{}"},
		{"negative version", `{"version": -1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFormat(t, root, tc.body)
			if _, err := storage.NewLocal(root); err == nil {
				t.Error("NewLocal accepted an invalid format.json")
			}
			if _, err := storage.OpenForRead(root); err == nil {
				t.Error("OpenForRead accepted an invalid format.json")
			}
		})
	}
}

// A crash after meta.json commits a snapshot but before index.json lists it
// leaves a valid index that omits it. Hidden from List, it was invisible to
// blame and GC (which could then delete its base), yet reappeared in any copy
// whose index was rebuilt. Opening the store must list it again; incomplete
// directories and snapshots that cannot be reconstructed stay out.
func TestOpenRecoversCommittedSnapshotsMissingFromIndex(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	snap := delta.Snapshot{key("ConfigMap", "default", "cfg"): []byte(`{"v":1}`)}
	first, err := s.PutFull(ctx, at(2026, 5, 20, 10, 0, 0, 0), snap)
	if err != nil {
		t.Fatal(err)
	}
	lost, err := s.PutDelta(ctx, at(2026, 5, 20, 10, 5, 0, 0), first.ID, delta.Delta{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// The crash state: index.json without the last snapshot.
	idx := filepath.Join(root, "index.json")
	b, err := json.Marshal([]types.SnapshotMeta{first})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idx, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Incomplete writes: a payload without meta.json, and a meta.json whose
	// ID does not match its directory.
	if err := os.MkdirAll(filepath.Join(root, "snapshots", "20260520T101000000Z"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "snapshots", "20260520T101000000Z", "delta.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mismatched := filepath.Join(root, "snapshots", "20260520T101500000Z")
	if err := os.MkdirAll(mismatched, 0o700); err != nil {
		t.Fatal(err)
	}
	wrong, _ := json.Marshal(types.SnapshotMeta{ID: "20260520T999999999Z", Kind: types.KindDelta})
	for name, body := range map[string][]byte{"meta.json": wrong, "delta.json": []byte(`{}`)} {
		if err := os.WriteFile(filepath.Join(mismatched, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A committed delta whose base is gone (GC deleted it while the delta
	// was unindexed) cannot be reconstructed, so recovering it would break
	// the guarantee that every listed snapshot is.
	broken := filepath.Join(root, "snapshots", "20260520T102000000Z")
	if err := os.MkdirAll(broken, 0o700); err != nil {
		t.Fatal(err)
	}
	brokenMeta, _ := json.Marshal(types.SnapshotMeta{ID: "20260520T102000000Z", Kind: types.KindDelta, PrevID: "20260520T090000000Z", Timestamp: at(2026, 5, 20, 10, 20, 0, 0)})
	for name, body := range map[string][]byte{"meta.json": brokenMeta, "delta.json": []byte(`{}`)} {
		if err := os.WriteFile(filepath.Join(broken, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ids := func(st *storage.Local) []types.SnapshotID {
		metas, err := st.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []types.SnapshotID
		for _, m := range metas {
			out = append(out, m.ID)
		}
		return out
	}
	want := []types.SnapshotID{first.ID, lost.ID}

	before, err := os.ReadFile(idx)
	if err != nil {
		t.Fatal(err)
	}
	ro, err := storage.OpenForRead(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(ro); !reflect.DeepEqual(got, want) {
		t.Errorf("read-only List = %v, want %v", got, want)
	}
	if after, _ := os.ReadFile(idx); !reflect.DeepEqual(after, before) {
		t.Error("read-only open rewrote index.json; repair is the writer's job")
	}

	w, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if got := ids(w); !reflect.DeepEqual(got, want) {
		t.Errorf("writer List = %v, want %v", got, want)
	}
	var persisted []types.SnapshotMeta
	if b, err := os.ReadFile(idx); err != nil || json.Unmarshal(b, &persisted) != nil || len(persisted) != 2 {
		t.Errorf("writer did not persist the recovered entry: %s", b)
	}
}

// Recovery reads every ancestor of an unindexed delta, not just its index
// entry: an indexed base can be damaged or half-way through a delete, and
// adopting the delta would list a snapshot nobody can reconstruct.
func TestOpenDoesNotRecoverOntoUnloadableAncestors(t *testing.T) {
	cases := map[string]func(t *testing.T, root string, base types.SnapshotMeta){
		"base payload corrupt": func(t *testing.T, root string, base types.SnapshotMeta) {
			p := filepath.Join(root, "snapshots", string(base.ID), "full.json")
			if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"base staged for deletion": func(t *testing.T, root string, base types.SnapshotMeta) {
			if err := os.MkdirAll(filepath.Join(root, ".deleting"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(root, "snapshots", string(base.ID)), filepath.Join(root, ".deleting", string(base.ID))); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			s, err := storage.NewLocal(root)
			if err != nil {
				t.Fatal(err)
			}
			base, err := s.PutFull(ctx, at(2026, 5, 20, 10, 0, 0, 0), delta.Snapshot{key("ConfigMap", "default", "cfg"): []byte(`{"v":1}`)})
			if err != nil {
				t.Fatal(err)
			}
			unindexed, err := s.PutDelta(ctx, at(2026, 5, 20, 10, 5, 0, 0), base.ID, delta.Delta{})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal([]types.SnapshotMeta{base})
			if err := os.WriteFile(filepath.Join(root, "index.json"), b, 0o600); err != nil {
				t.Fatal(err)
			}
			damage(t, root, base)

			ro, err := storage.OpenForRead(root)
			if err != nil {
				t.Fatal(err)
			}
			metas, err := ro.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range metas {
				if m.ID == unindexed.ID {
					t.Fatalf("recovered %s, whose base cannot be loaded", unindexed.ID)
				}
			}
		})
	}
}
