package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Franklin-Osede/kube-time-machine/internal/delta"
	"github.com/Franklin-Osede/kube-time-machine/internal/storage"
	"github.com/Franklin-Osede/kube-time-machine/pkg/types"
)

// blameOp is what happened to the target resource at a snapshot.
type blameOp string

const (
	opCreated  blameOp = "CREATED"
	opModified blameOp = "MODIFIED"
	opRemoved  blameOp = "REMOVED"
)

// blameEntry is one row of the blame timeline.
type blameEntry struct {
	Time time.Time
	Op   blameOp
	// Managers is the comma-separated set of field managers on the resource at
	// this point, from ktm.io/managers. Not "actors": managedFields lists every
	// manager owning any field, so it cannot say which one made this change.
	Managers   string
	SnapshotID types.SnapshotID
	// Uncertain marks a row whose order against the row before it is not
	// known: the clock went backwards, or the snapshot it was built on is
	// not listed. Its state is still the snapshot's.
	Uncertain bool
}

func newBlameCmd(opts *Options) *cobra.Command {
	var namespace string

	cmd := &cobra.Command{
		Use:   "blame <kind>/<namespace>/<name>",
		Short: "Show the timeline of changes for one resource",
		Long: "blame walks the snapshot history forward and reports every point in time at\n" +
			"which the target resource was created, modified, or removed. It reconstructs\n" +
			"the state at each snapshot and compares it with the snapshot before it, which\n" +
			"also catches deletes that land on a full-snapshot tick. A delta is compared\n" +
			"with the snapshot it was built on. A full snapshot does not record what came\n" +
			"before it, so a full stamped earlier than a snapshot walked before it is\n" +
			"marked ?. A clock that steps back past the whole earlier run is not detected.\n\n" +
			"Snapshots that cannot be read are left out and named, and blame exits non-zero.\n\n" +
			"--namespace only fills in the namespace when the argument leaves it\n" +
			"empty (Kind//Name); a namespace in the argument always wins.\n\n" +
			"The MANAGERS column lists the Kubernetes field managers observed on the\n" +
			"resource at that point — every manager owning any field, taken from\n" +
			"managedFields. It is a set of candidates, NOT proof that one of them made\n" +
			"the change on that row.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target, err := parseKeyFilter(args[0])
			if err != nil {
				return err
			}
			return runBlame(cmd.OutOrStdout(), opts.StorageDir, target, namespace)
		},
	}
	cmd.Flags().StringVar(&namespace, "namespace", "", "namespace to use when the argument leaves it empty (Kind//Name)")
	return cmd
}

func runBlame(out io.Writer, storageDir string, target delta.Key, namespace string) error {
	store, err := storage.OpenForRead(storageDir)
	if err != nil {
		return fmt.Errorf("open storage at %s: %w", storageDir, err)
	}

	// --namespace applies only when the positional arg leaves the namespace
	// empty (Kind//Name); otherwise the positional arg wins.
	if namespace != "" && target.Namespace == "" {
		target.Namespace = namespace
	}

	entries, skipped, err := computeBlame(context.Background(), store, target)
	if err != nil {
		return err
	}

	if len(entries) == 0 && len(skipped) == 0 {
		fmt.Fprintf(out, "no history found for %s in %s\n", keyString(target), storageDir)
		return nil
	}

	if len(entries) > 0 {
		uncertain := false
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "TIME\tOP\tMANAGERS\tSNAPSHOT")
		for _, e := range entries {
			managers := e.Managers
			if managers == "" {
				managers = "-"
			}
			op := string(e.Op)
			if e.Uncertain {
				op += "?"
				uncertain = true
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", e.Time.Format(time.RFC3339), op, managers, e.SnapshotID)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if uncertain {
			fmt.Fprintln(out, "\n?: the order of this row against the one above is not known (the agent's clock went backwards, or the snapshot it builds on is not listed). Its state is still that snapshot's.")
		}
	}
	if len(skipped) > 0 {
		return fmt.Errorf("%d snapshot(s) could not be read and were left out, so the timeline may miss changes recorded in them: %s",
			len(skipped), joinIDs(skipped))
	}
	return nil
}

func joinIDs(ids []types.SnapshotID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	return strings.Join(parts, ", ")
}

// computeBlame walks the history in chain order and emits an entry whenever
// the target appears, changes or disappears. It returns the IDs of snapshots
// it could not read; they are left out rather than ending the walk.
//
// Every row's state is the state reconstruct gives for that snapshot, and a
// delta's operation is judged against the snapshot it was built on (its
// PrevID). Timestamp order is not chain order after a clock step back: a
// restarted agent's first full can sort before the old run's last delta. A
// full records no predecessor, so it is compared with the snapshot walked
// before it, and the row is marked Uncertain when the clock visibly went
// backwards there.
//
// States are compared, not delta entries, because a delete that lands on a
// full-snapshot tick shows up only as absence from the full.
func computeBlame(ctx context.Context, store storage.Store, target delta.Key) ([]blameEntry, []types.SnapshotID, error) {
	metas, err := store.List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list snapshots: %w", err)
	}

	type view struct {
		present bool
		state   delta.State
	}
	var (
		entries []blameEntry
		skipped []types.SnapshotID
		running delta.Snapshot
		head    types.SnapshotID // the snapshot running holds; "" when unknown
		prev    view             // the target in the last snapshot read
		latest  time.Time        // the latest timestamp walked so far
		views   = map[types.SnapshotID]view{}
	)

	for _, meta := range chainOrder(metas) {
		walkedBefore := latest
		if meta.Timestamp.After(latest) {
			latest = meta.Timestamp
		}

		// Every delta is read, even one whose Kinds excludes the target: an
		// unreadable link breaks every snapshot built on it, and snapshot
		// show would fail on them.
		var cur delta.Snapshot
		if meta.Kind == types.KindDelta && head != "" && meta.PrevID == head {
			loaded, err := store.Get(ctx, meta.ID)
			if err == nil && loaded.Meta.Kind != types.KindDelta {
				err = fmt.Errorf("snapshot %s is indexed as a delta but stored as %q", meta.ID, loaded.Meta.Kind)
			}
			if err != nil {
				skipped, head = append(skipped, meta.ID), ""
				continue
			}
			cur = delta.Apply(running, loaded.Delta)
		} else if cur, err = reconstruct(ctx, store, meta.ID); err != nil {
			skipped, head = append(skipped, meta.ID), ""
			continue
		}
		running, head = cur, meta.ID

		st, present := running[target]
		now := view{present: present, state: st}
		views[meta.ID] = now

		before, uncertain := prev, false
		if meta.Kind == types.KindDelta {
			if v, ok := views[meta.PrevID]; ok {
				before = v
			} else {
				// Its base loads (reconstruct succeeded) but is not listed.
				uncertain = true
			}
		} else if meta.Timestamp.Before(walkedBefore) {
			uncertain = true
		}
		prev = now

		e := blameEntry{Time: meta.Timestamp, SnapshotID: meta.ID, Uncertain: uncertain}
		switch {
		case !before.present && now.present:
			e.Op, e.Managers = opCreated, managersFromState(now.state)
		case before.present && !now.present:
			// Deleted: report the last-known managers.
			e.Op, e.Managers = opRemoved, managersFromState(before.state)
		case before.present && now.present && !bytes.Equal(before.state, now.state):
			e.Op, e.Managers = opModified, managersFromState(now.state)
		default:
			continue
		}
		entries = append(entries, e)
	}
	return entries, skipped, nil
}

// chainOrder orders metas, which come in timestamp order, so that every delta
// follows the snapshot it was built on. Roots, meaning fulls and deltas whose
// PrevID is not listed, keep timestamp order, and each is followed by its
// descendants before the next root. Snapshots on a PrevID cycle come last;
// reconstruct rejects them.
func chainOrder(metas []types.SnapshotMeta) []types.SnapshotMeta {
	listed := make(map[types.SnapshotID]bool, len(metas))
	for _, m := range metas {
		listed[m.ID] = true
	}
	children := map[types.SnapshotID][]types.SnapshotMeta{}
	var roots []types.SnapshotMeta
	for _, m := range metas {
		if m.Kind == types.KindDelta && listed[m.PrevID] {
			children[m.PrevID] = append(children[m.PrevID], m)
		} else {
			roots = append(roots, m)
		}
	}

	out := make([]types.SnapshotMeta, 0, len(metas))
	visited := make(map[types.SnapshotID]bool, len(metas))
	for _, root := range roots {
		// Iterative: a chain can be thousands of deltas long.
		stack := []types.SnapshotMeta{root}
		for len(stack) > 0 {
			m := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if visited[m.ID] {
				continue
			}
			visited[m.ID] = true
			out = append(out, m)
			kids := children[m.ID]
			for i := len(kids) - 1; i >= 0; i-- {
				stack = append(stack, kids[i])
			}
		}
	}
	for _, m := range metas {
		if !visited[m.ID] {
			out = append(out, m)
		}
	}
	return out
}

// managersFromState returns the ktm.io/managers annotation of s, or "" when
// it is absent or s cannot be parsed. See blameEntry.Managers for what it
// does and does not prove.
func managersFromState(s delta.State) string {
	if s == nil {
		return ""
	}
	var obj struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(s, &obj); err != nil {
		return ""
	}
	return obj.Metadata.Annotations[types.ManagersAnnotation]
}
