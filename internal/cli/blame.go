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
}

func newBlameCmd(opts *Options) *cobra.Command {
	var namespace string

	cmd := &cobra.Command{
		Use:   "blame <kind>/<namespace>/<name>",
		Short: "Show the timeline of changes for one resource",
		Long: "blame walks the snapshot history forward and reports every point in time at\n" +
			"which the target resource was created, modified, or removed. Unlike a naive\n" +
			"scan of delta `removed` entries, this algorithm reconstructs the full snapshot\n" +
			"state at each step and compares against the previous step — which is the only\n" +
			"way to detect deletes that happen to land on a full-snapshot tick.\n\n" +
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
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "TIME\tOP\tMANAGERS\tSNAPSHOT")
		for _, e := range entries {
			managers := e.Managers
			if managers == "" {
				managers = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", e.Time.Format(time.RFC3339), e.Op, managers, e.SnapshotID)
		}
		if err := w.Flush(); err != nil {
			return err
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

// computeBlame walks the history in Store.List order and emits an entry
// whenever the target appears, changes or disappears. It returns the IDs of
// snapshots it could not read; they are left out rather than ending the walk.
//
// Every row's state is the state reconstruct gives for that snapshot. A delta
// is applied to the running state only when its PrevID is the snapshot just
// processed; otherwise its chain is reconstructed. List order is timestamp
// order, which is not chain order after a clock step back: the first full of
// a restarted agent can sort before the old run's last delta, and applying
// that delta to the new full produced a state no snapshot has. Full
// snapshots carry no PrevID, so rows stay in timestamp order; only the state
// of each row is guaranteed.
//
// States are compared, not delta entries, because a delete that lands on a
// full-snapshot tick shows up only as absence from the full.
func computeBlame(ctx context.Context, store storage.Store, target delta.Key) ([]blameEntry, []types.SnapshotID, error) {
	metas, err := store.List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list snapshots: %w", err)
	}

	var (
		entries  []blameEntry
		skipped  []types.SnapshotID
		running  delta.Snapshot
		head     types.SnapshotID // the snapshot running holds; "" when unknown
		prevPres bool
		prevSt   delta.State
	)

	for _, meta := range metas {
		onChain := meta.Kind == types.KindDelta && head != "" && meta.PrevID == head

		// A delta on the running chain whose Kinds excludes the target kind
		// leaves the target as it was. An empty Kinds is unknown, so it is
		// loaded.
		if onChain && len(meta.Kinds) > 0 && !kindsContain(meta.Kinds, target.Kind) {
			head = meta.ID
			continue
		}

		var cur delta.Snapshot
		if onChain {
			loaded, err := store.Get(ctx, meta.ID)
			if err == nil && loaded.Meta.Kind != types.KindDelta {
				err = fmt.Errorf("snapshot %s is indexed as a delta but stored as %q", meta.ID, loaded.Meta.Kind)
			}
			if err != nil {
				skipped, head = append(skipped, meta.ID), ""
				continue
			}
			cur = delta.Apply(running, loaded.Delta)
		} else {
			// A full, or a delta whose base is not the snapshot just
			// processed.
			if cur, err = reconstruct(ctx, store, meta.ID); err != nil {
				skipped, head = append(skipped, meta.ID), ""
				continue
			}
		}
		running, head = cur, meta.ID

		curSt, curPres := running[target]

		switch {
		case !prevPres && curPres:
			entries = append(entries, blameEntry{Time: meta.Timestamp, Op: opCreated, Managers: managersFromState(curSt), SnapshotID: meta.ID})
		case prevPres && !curPres:
			// Deleted: report the last-known managers.
			entries = append(entries, blameEntry{Time: meta.Timestamp, Op: opRemoved, Managers: managersFromState(prevSt), SnapshotID: meta.ID})
		case prevPres && curPres && !bytes.Equal(prevSt, curSt):
			entries = append(entries, blameEntry{Time: meta.Timestamp, Op: opModified, Managers: managersFromState(curSt), SnapshotID: meta.ID})
		}

		prevPres = curPres
		prevSt = curSt
	}
	return entries, skipped, nil
}

// kindsContain reports whether kinds contains kind.
func kindsContain(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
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
