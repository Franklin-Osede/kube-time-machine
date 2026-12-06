package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Franklin-Osede/kube-time-machine/internal/agent"
	"github.com/Franklin-Osede/kube-time-machine/internal/delta"
	"github.com/Franklin-Osede/kube-time-machine/internal/kubeclient"
	"github.com/Franklin-Osede/kube-time-machine/internal/storage"
	"github.com/Franklin-Osede/kube-time-machine/pkg/types"
)

func newRollbackCmd(opts *Options) *cobra.Command {
	var (
		snapshotID  string
		kubeconfig  string
		kubeContext string
		autoYes     bool
		allowCreate bool
	)

	cmd := &cobra.Command{
		Use:   "rollback <kind>/<namespace>/<name>",
		Short: "Roll a single resource back to a previous snapshot",
		Long: "Reconstructs the target snapshot, fetches the current live resource from\n" +
			"the cluster, shows a diff between the two, asks for confirmation, then issues\n" +
			"an Update using the live ResourceVersion captured during the preview. If the\n" +
			"resource has changed in the cluster between preview and apply, Kubernetes\n" +
			"rejects the update (optimistic locking) — re-run ktm rollback to see the new\n" +
			"state and confirm again.\n\n" +
			"The target cluster is always printed before anything is applied, including\n" +
			"under --yes.\n\n" +
			"If the resource no longer exists, rollback stops rather than recreating it:\n" +
			"a deliberate deletion must not be silently undone. Pass --allow-create to\n" +
			"opt into recreation.\n\n" +
			"A Deployment keeps its live replica count: scaling done since the snapshot,\n" +
			"by an HPA or by hand, is not undone.\n\n" +
			"Supported kinds: Deployment, ConfigMap.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if snapshotID == "" {
				return fmt.Errorf("--to <snapshot-id> is required")
			}
			target, err := parseKeyFilter(args[0])
			if err != nil {
				return err
			}
			// Refuse before opening storage or the cluster, so the error
			// names the real problem rather than a missing resource.
			if target.Kind != agent.KindDeployment && target.Kind != agent.KindConfigMap {
				return fmt.Errorf("rollback supports only Deployment and ConfigMap (got %q)", target.Kind)
			}
			return runRollback(cmd.OutOrStdout(), os.Stdin,
				opts.StorageDir, kubeconfig, kubeContext, target,
				types.SnapshotID(snapshotID), autoYes, allowCreate, kubeclient.NewClientForContext)
		},
	}
	cmd.Flags().StringVar(&snapshotID, "to", "", "snapshot ID to roll back to")
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "", "path to kubeconfig (empty = try in-cluster, $KUBECONFIG, ~/.kube/config)")
	cmd.Flags().StringVar(&kubeContext, "context", "", "kubeconfig context to use (default: the current context); setting it skips in-cluster config")
	cmd.Flags().BoolVar(&autoYes, "yes", false, "skip interactive confirmation (for scripts and CI); the target cluster is still printed")
	cmd.Flags().BoolVar(&allowCreate, "allow-create", false, "recreate the resource if it no longer exists in the cluster")
	return cmd
}

func runRollback(
	out io.Writer,
	in io.Reader,
	storageDir, kubeconfig, kubeContext string,
	target delta.Key,
	snapshotID types.SnapshotID,
	autoYes, allowCreate bool,
	newClient func(string, string) (kubernetes.Interface, kubeclient.Target, error),
) error {
	store, err := storage.OpenForRead(storageDir)
	if err != nil {
		return fmt.Errorf("open storage at %s: %w", storageDir, err)
	}
	ctx := context.Background()

	snap, err := reconstruct(ctx, store, snapshotID)
	if err != nil {
		return err
	}
	payload, ok := snap[target]
	if !ok {
		return fmt.Errorf("resource %s is not present in snapshot %s", keyString(target), snapshotID)
	}

	client, clusterTarget, err := newClient(kubeconfig, kubeContext)
	if err != nil {
		return err
	}

	// Always print the destination: --yes skips the prompt, never the
	// disclosure, so a rollback cannot silently hit the wrong cluster.
	fmt.Fprintf(out, "cluster:  %s\n", clusterTarget)
	if clusterTarget.User != "" {
		fmt.Fprintf(out, "user:     %s\n", clusterTarget.User)
	}
	fmt.Fprintf(out, "target:   %s\n", keyString(target))
	fmt.Fprintf(out, "snapshot: %s\n\n", snapshotID)

	switch target.Kind {
	case agent.KindDeployment:
		return rollbackDeployment(ctx, out, in, client, target, payload, autoYes, allowCreate)
	case agent.KindConfigMap:
		return rollbackConfigMap(ctx, out, in, client, target, payload, autoYes, allowCreate)
	default:
		return fmt.Errorf("rollback supports only Deployment and ConfigMap (got %q)", target.Kind)
	}
}

// rollbackDeployment updates a Deployment to payload, or with allowCreate
// recreates it on 404 (ADR-0006). rollbackConfigMap duplicates it on purpose:
// an abstraction over two kinds would hide which kinds are supported.
func rollbackDeployment(
	ctx context.Context,
	out io.Writer,
	in io.Reader,
	client kubernetes.Interface,
	target delta.Key,
	payload delta.State,
	autoYes, allowCreate bool,
) error {
	api := client.AppsV1().Deployments(target.Namespace)

	live, err := api.Get(ctx, target.Name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		if !allowCreate {
			return fmt.Errorf("%s no longer exists in the cluster. Rollback will not recreate it, because a deliberate deletion must not be silently undone. Re-run with --allow-create to recreate it from snapshot", keyString(target))
		}
		return createDeployment(ctx, out, in, api, target, payload, autoYes)
	}
	if err != nil {
		return fmt.Errorf("get Deployment %s: %w", keyString(target), err)
	}

	// The Update uses the ResourceVersion read here. Never Get again after
	// the prompt: that would absorb changes the user never saw (ADR-0006).
	previewRV := live.ResourceVersion

	var targetDep appsv1.Deployment
	if err := json.Unmarshal(payload, &targetDep); err != nil {
		return fmt.Errorf("unmarshal target Deployment payload: %w", err)
	}
	prepareForWrite(&targetDep.ObjectMeta, &live.ObjectMeta)
	replicasNote := keepLiveReplicas(&targetDep, live)

	// The preview renders the object that will be written, so what the user
	// confirms is what the Update sends. Both sides go through the recorder's
	// marshaller (ADR-0005) to hide server-owned churn.
	liveView := live.DeepCopy()
	stripServerOwned(&liveView.ObjectMeta)
	_, beforeBytes, err := agent.MarshalDeployment(liveView)
	if err != nil {
		return fmt.Errorf("render preview for %s: %w", keyString(target), err)
	}
	_, afterBytes, err := agent.MarshalDeployment(&targetDep)
	if err != nil {
		return fmt.Errorf("render preview for %s: %w", keyString(target), err)
	}
	if replicasNote != "" {
		fmt.Fprintln(out, replicasNote)
	}
	if err := showPreviewAndConfirm(out, in, target, beforeBytes, afterBytes, autoYes); err != nil {
		return err
	}

	// stripServerOwned cleared it. The API server answers 409 Conflict if the
	// object changed since the preview.
	targetDep.ResourceVersion = previewRV

	if _, err := api.Update(ctx, &targetDep, metav1.UpdateOptions{}); err != nil {
		if k8serrors.IsConflict(err) {
			return fmt.Errorf("rollback rejected: %s changed in the cluster between preview and apply. Re-run `ktm rollback` to see the new state and confirm again", keyString(target))
		}
		return fmt.Errorf("update Deployment %s: %w", keyString(target), err)
	}
	// The API server accepted the object shown in the preview; that is all
	// ktm verified. Admission webhooks may have changed it, and the rollout
	// itself is the Deployment controller's to finish.
	fmt.Fprintf(out, "rollback applied: Kubernetes accepted the update to %s. Follow the rollout with `kubectl rollout status deployment/%s -n %s`.\n",
		keyString(target), target.Name, target.Namespace)
	return nil
}

// keepLiveReplicas gives target the live replica count and returns a note
// for the user when the snapshot recorded a different one.
//
// Replicas belong to whatever scales the Deployment now: an HPA, or an
// operator adding capacity under load. Restoring a recorded count could cut
// capacity in the middle of an incident, and `kubectl rollout undo`, which
// users compare rollback with, leaves replicas alone too. Only Update keeps
// them; Create has no live object and uses the snapshot's.
func keepLiveReplicas(target, live *appsv1.Deployment) string {
	recorded, current := replicasOrDefault(target.Spec.Replicas), replicasOrDefault(live.Spec.Replicas)
	target.Spec.Replicas = live.Spec.Replicas
	if recorded == current {
		return ""
	}
	return fmt.Sprintf("note: keeping the live replicas (%d); the snapshot had %d. Scale separately if you need the recorded count.\n", current, recorded)
}

// replicasOrDefault applies the API server's default of 1 to an unset count.
func replicasOrDefault(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}

func rollbackConfigMap(
	ctx context.Context,
	out io.Writer,
	in io.Reader,
	client kubernetes.Interface,
	target delta.Key,
	payload delta.State,
	autoYes, allowCreate bool,
) error {
	api := client.CoreV1().ConfigMaps(target.Namespace)

	live, err := api.Get(ctx, target.Name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		if !allowCreate {
			return fmt.Errorf("%s no longer exists in the cluster. Rollback will not recreate it, because a deliberate deletion must not be silently undone. Re-run with --allow-create to recreate it from snapshot", keyString(target))
		}
		return createConfigMap(ctx, out, in, api, target, payload, autoYes)
	}
	if err != nil {
		return fmt.Errorf("get ConfigMap %s: %w", keyString(target), err)
	}

	previewRV := live.ResourceVersion

	var targetCM corev1.ConfigMap
	if err := json.Unmarshal(payload, &targetCM); err != nil {
		return fmt.Errorf("unmarshal target ConfigMap payload: %w", err)
	}
	prepareForWrite(&targetCM.ObjectMeta, &live.ObjectMeta)

	// Preview the object that will be written; see rollbackDeployment.
	liveView := live.DeepCopy()
	stripServerOwned(&liveView.ObjectMeta)
	_, beforeBytes, err := agent.MarshalConfigMap(liveView)
	if err != nil {
		return fmt.Errorf("render preview for %s: %w", keyString(target), err)
	}
	_, afterBytes, err := agent.MarshalConfigMap(&targetCM)
	if err != nil {
		return fmt.Errorf("render preview for %s: %w", keyString(target), err)
	}
	if err := showPreviewAndConfirm(out, in, target, beforeBytes, afterBytes, autoYes); err != nil {
		return err
	}

	targetCM.ResourceVersion = previewRV

	if _, err := api.Update(ctx, &targetCM, metav1.UpdateOptions{}); err != nil {
		if k8serrors.IsConflict(err) {
			return fmt.Errorf("rollback rejected: %s changed in the cluster between preview and apply. Re-run `ktm rollback` to see the new state and confirm again", keyString(target))
		}
		return fmt.Errorf("update ConfigMap %s: %w", keyString(target), err)
	}
	// Accepted, not verified: admission webhooks may have changed it, and
	// pods that mount it pick the change up on their own schedule.
	fmt.Fprintf(out, "rollback applied: Kubernetes accepted the update to %s.\n", keyString(target))
	return nil
}

func createDeployment(
	ctx context.Context,
	out io.Writer,
	in io.Reader,
	api interface {
		Create(context.Context, *appsv1.Deployment, metav1.CreateOptions) (*appsv1.Deployment, error)
	},
	target delta.Key,
	payload delta.State,
	autoYes bool,
) error {
	var dep appsv1.Deployment
	if err := json.Unmarshal(payload, &dep); err != nil {
		return fmt.Errorf("unmarshal Deployment payload: %w", err)
	}
	if err := refuseLifecycleOnCreate(target, &dep.ObjectMeta); err != nil {
		return err
	}
	fmt.Fprintf(out, "Deployment %s does not exist in the cluster; will be CREATED from snapshot.\n", keyString(target))
	prepareForWrite(&dep.ObjectMeta, nil)
	_, view, err := agent.MarshalDeployment(&dep)
	if err != nil {
		return fmt.Errorf("render preview for %s: %w", keyString(target), err)
	}
	if err := showCreatePreviewAndConfirm(out, in, view, autoYes); err != nil {
		return err
	}
	if _, err := api.Create(ctx, &dep, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create Deployment %s: %w", keyString(target), err)
	}
	fmt.Fprintf(out, "rollback applied: %s created from snapshot\n", keyString(target))
	return nil
}

func createConfigMap(
	ctx context.Context,
	out io.Writer,
	in io.Reader,
	api interface {
		Create(context.Context, *corev1.ConfigMap, metav1.CreateOptions) (*corev1.ConfigMap, error)
	},
	target delta.Key,
	payload delta.State,
	autoYes bool,
) error {
	var cm corev1.ConfigMap
	if err := json.Unmarshal(payload, &cm); err != nil {
		return fmt.Errorf("unmarshal ConfigMap payload: %w", err)
	}
	if err := refuseLifecycleOnCreate(target, &cm.ObjectMeta); err != nil {
		return err
	}
	fmt.Fprintf(out, "ConfigMap %s does not exist in the cluster; will be CREATED from snapshot.\n", keyString(target))
	prepareForWrite(&cm.ObjectMeta, nil)
	_, view, err := agent.MarshalConfigMap(&cm)
	if err != nil {
		return fmt.Errorf("render preview for %s: %w", keyString(target), err)
	}
	if err := showCreatePreviewAndConfirm(out, in, view, autoYes); err != nil {
		return err
	}
	if _, err := api.Create(ctx, &cm, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create ConfigMap %s: %w", keyString(target), err)
	}
	fmt.Fprintf(out, "rollback applied: %s created from snapshot\n", keyString(target))
	return nil
}

// errAborted means the user did not confirm and nothing was written. It is
// an error so that a declined or unanswered prompt exits non-zero and a
// script cannot mistake it for an applied rollback.
var errAborted = errors.New("rollback aborted: nothing was written")

// showPreviewAndConfirm prints the diff from the sanitised live state to the
// object about to be written, then prompts. It returns nil to proceed.
func showPreviewAndConfirm(
	out io.Writer,
	in io.Reader,
	target delta.Key,
	beforeBytes delta.State,
	payload delta.State,
	autoYes bool,
) error {
	d := delta.Delta{
		Modified: map[delta.Key]delta.State{target: payload},
	}
	prev := delta.Snapshot{target: beforeBytes}
	fmt.Fprintln(out, "--- preview (apply will Update with the ResourceVersion read above) ---")
	printDelta(out, d, prev)
	if autoYes {
		return nil
	}
	return promptConfirm(in, out)
}

func showCreatePreviewAndConfirm(out io.Writer, in io.Reader, payload delta.State, autoYes bool) error {
	fmt.Fprintln(out, "--- preview of resource to be created ---")
	for _, line := range prettyLines(payload) {
		fmt.Fprintln(out, "  + "+line)
	}
	if autoYes {
		return nil
	}
	return promptConfirm(in, out)
}

// promptConfirm prints a [y/N] prompt and reads one line from in. Only "y"
// or "yes", in any case, confirms; anything else returns errAborted.
func promptConfirm(in io.Reader, out io.Writer) error {
	fmt.Fprint(out, "Apply rollback? [y/N]: ")
	line, err := bufio.NewReader(in).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	if answer == "y" || answer == "yes" {
		return nil
	}
	if err != nil && answer == "" {
		// No terminal, or stdin closed: nobody answered.
		fmt.Fprintln(out)
		return fmt.Errorf("%w (no answer on stdin; pass --yes to apply without a prompt)", errAborted)
	}
	return errAborted
}

// prepareForWrite turns snapshot metadata into metadata safe to send to the
// API server. live is the current object's metadata, or nil on create.
//
// It strips server-owned fields and ktm.io/* annotations. Annotations the
// recorder does not store take their live value, never the payload's: the
// snapshot is silent about them, so a full Update would otherwise delete them,
// and the preview never shows them.
//
// ownerReferences and finalizers also take their live value. They tie the
// object to other objects' lifecycles: an owner UID from the snapshot may no
// longer exist, which makes the garbage collector delete the object, and an
// old finalizer list drops or re-adds protections that other controllers
// manage. See ADR-0006.
func prepareForWrite(m, live *metav1.ObjectMeta) {
	stripServerOwned(m)
	if live != nil {
		m.OwnerReferences = live.OwnerReferences
		m.Finalizers = live.Finalizers
	}
	for k := range m.Annotations {
		if strings.HasPrefix(k, types.AnnotationPrefix) || agent.IsUnrecordedAnnotation(k) {
			delete(m.Annotations, k)
		}
	}
	if live != nil {
		for k, v := range live.Annotations {
			if agent.IsUnrecordedAnnotation(k) {
				if m.Annotations == nil {
					m.Annotations = make(map[string]string)
				}
				m.Annotations[k] = v
			}
		}
	}
	if len(m.Annotations) == 0 {
		m.Annotations = nil
	}
}

// refuseLifecycleOnCreate refuses to recreate an object whose snapshot has
// ownerReferences or finalizers. Kept, they point at owner UIDs that may be
// gone and protections nobody will release; dropped, the object is detached
// from its owner. Neither is a faithful rollback, so the user decides.
func refuseLifecycleOnCreate(target delta.Key, m *metav1.ObjectMeta) error {
	var held []string
	for _, o := range m.OwnerReferences {
		held = append(held, fmt.Sprintf("ownerReference %s/%s (uid %s)", o.Kind, o.Name, o.UID))
	}
	for _, f := range m.Finalizers {
		held = append(held, "finalizer "+f)
	}
	if len(held) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to recreate %s: the snapshot has %s. Recreating it would reuse references to objects that may no longer exist, or leave protections no controller will release. Nothing was written. Recreate the owner instead, or create the object by hand from `ktm snapshot show`",
		keyString(target), strings.Join(held, ", "))
}

// stripServerOwned clears the metadata the API server owns. A write ignores
// or rejects these fields, so leaving them in the preview would show a change
// the write does not make.
func stripServerOwned(m *metav1.ObjectMeta) {
	m.DeletionTimestamp = nil
	m.DeletionGracePeriodSeconds = nil
	m.ResourceVersion = ""
	m.UID = ""
	m.CreationTimestamp = metav1.Time{}
	m.Generation = 0
	m.ManagedFields = nil
	m.SelfLink = ""
}
