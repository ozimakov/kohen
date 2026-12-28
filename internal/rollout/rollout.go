// Package rollout computes the Kohen config version, stamps it per the sync's
// rollout mode, and evaluates rollout progress (SPEC §9, R-CONS, R-VERSION,
// R-ROLLOUT.1–.6).
//
// Version stamping locations (R-VERSION):
//   - rollout: auto — pod-template annotation kohen.dev/config-sha (triggers a
//     rolling restart); performed by package wire during workload wiring.
//   - rollout: none — the workload OBJECT's annotation (no pod-template change,
//     so no restart); performed here by StampNoRestart.
package rollout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
)

// StampFieldManager owns ONLY the workload object-level config-sha annotation
// written in rollout: none mode. It is deliberately distinct from the wire
// package's field manager (which owns the pod-template volume/mount/annotation):
// two Server-Side Apply requests by the *same* manager replace that manager's
// entire owned field set, so sharing a manager between the object-metadata stamp
// and the pod-template wiring would make each apply retract the other's fields
// (stripping the config volume and churning the pod template every reconcile).
const StampFieldManager = "kohen-stamp"

// ShortCommitLen is the number of leading hex characters used in the version
// string (long enough to be collision-resistant, short enough to be readable).
const ShortCommitLen = 12

// ShortCommit returns the abbreviated commit SHA used in version strings.
func ShortCommit(commit string) string {
	if len(commit) <= ShortCommitLen {
		return commit
	}
	return commit[:ShortCommitLen]
}

// HashLen is the number of leading hex characters kept for the "cfg:" and
// "sec:" components: long enough to be collision-resistant, short enough to stay
// readable in status and metadata.
const HashLen = 12

// ContentHash fingerprints rendered config. It depends only on keys and
// contents, so commits that do not touch a sync's path leave it unchanged.
// Entries are length-prefixed and typed so distinct trees cannot collide by
// concatenation.
func ContentHash(data map[string]string, binaryData map[string][]byte) string {
	h := sha256.New()
	entry := func(kind, key string, value []byte) {
		fmt.Fprintf(h, "%s %d %s %d ", kind, len(key), key, len(value))
		h.Write(value)
	}
	for _, k := range slices.Sorted(maps.Keys(data)) {
		entry("text", k, []byte(data[k]))
	}
	for _, k := range slices.Sorted(maps.Keys(binaryData)) {
		entry("binary", k, binaryData[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:HashLen]
}

// Version returns the config version (R-CONS):
//
//	git:<short-commit>-cfg:<content hash>[-sec:<hash of env-surfaced tokens>]
//
// The cfg and sec components identify what the workload consumes; the git
// component records the commit that introduced it. Tokens are sorted before
// hashing so the result is independent of reference order. Only env-surfaced
// tokens participate: file-surfaced rotation is delivered by kubelet and MUST
// NOT change the version (R8.5). Tokens are metadata-derived, never secret
// values (R8.10).
func Version(commit, contentHash string, envTokens []string) string {
	v := "git:" + ShortCommit(commit) + "-cfg:" + contentHash
	if len(envTokens) == 0 {
		return v
	}
	sorted := slices.Sorted(slices.Values(envTokens))
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\x00")))
	return v + "-sec:" + hex.EncodeToString(sum[:])[:HashLen]
}

// Effective returns the version the workload should carry: the current stamp
// when it already identifies the same config and secrets as desired, otherwise
// desired. A commit that leaves this sync's content untouched therefore keeps
// the existing stamp and triggers no rollout (R-ROLLOUT.2).
//
// Stamps written before the cfg component existed are matched on the commit
// instead, so upgrading the operator does not restart workloads.
func Effective(stamp, desired string) string {
	s, d := parseVersion(stamp), parseVersion(desired)
	same := s.cfg != "" && s.cfg == d.cfg
	if s.cfg == "" {
		same = s.git != "" && s.git == d.git
	}
	if same && s.sec == d.sec {
		return stamp
	}
	return desired
}

type versionParts struct{ git, cfg, sec string }

func parseVersion(v string) versionParts {
	var p versionParts
	for _, part := range strings.Split(v, "-") {
		name, value, _ := strings.Cut(part, ":")
		switch name {
		case "git":
			p.git = value
		case "cfg":
			p.cfg = value
		case "sec":
			p.sec = value
		}
	}
	return p
}

// StatefulSetSupported reports whether a StatefulSet's update strategy can be
// driven by a version stamp. OnDelete is unsupported (R-ROLLOUT.5).
func StatefulSetSupported(s *appsv1.StatefulSet) (bool, string) {
	if s.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return false, "StatefulSet uses the OnDelete update strategy, which cannot be triggered by a version stamp"
	}
	return true, ""
}

// DaemonSetSupported reports whether a DaemonSet's update strategy can be driven
// by a version stamp. OnDelete is unsupported (R-ROLLOUT.5).
func DaemonSetSupported(d *appsv1.DaemonSet) (bool, string) {
	if d.Spec.UpdateStrategy.Type == appsv1.OnDeleteDaemonSetStrategyType {
		return false, "DaemonSet uses the OnDelete update strategy, which cannot be triggered by a version stamp"
	}
	return true, ""
}

// DeploymentSupported reports whether a Deployment's strategy is safe to drive
// with a version stamp. Recreate causes a full-downtime restart on every config
// change, so Kohen refuses to stamp it and surfaces UnsupportedStrategy rather
// than silently taking the workload down (R-ROLLOUT.5).
func DeploymentSupported(d *appsv1.Deployment) (bool, string) {
	if d.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		return false, "Deployment uses the Recreate strategy, which would cause full downtime on every config change; use RollingUpdate or rollout: none"
	}
	return true, ""
}

// Progress describes rollout state, with a reason aligned to §11.4.
type Progress struct {
	Complete bool
	// Partial marks a rollout that is complete as far as it goes while some pods
	// deliberately stay on the previous version (StatefulSet partition).
	Partial bool
	Reason  string
	Message string
}

func rollingOut(msg string) Progress {
	return Progress{Complete: false, Reason: kohenv1alpha1.ReasonRollingOut, Message: msg}
}

// DeploymentProgress evaluates a Deployment's rollout, mirroring `kubectl rollout
// status` semantics.
func DeploymentProgress(d *appsv1.Deployment) Progress {
	desired := int32(1)
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing &&
			c.Status == corev1.ConditionFalse &&
			c.Reason == "ProgressDeadlineExceeded" {
			return Progress{Complete: false, Reason: kohenv1alpha1.ReasonProgressDeadlineExceeded, Message: c.Message}
		}
	}
	if d.Status.ObservedGeneration < d.Generation {
		return rollingOut("waiting for the deployment controller to observe the updated generation")
	}
	if d.Status.UpdatedReplicas < desired {
		return rollingOut(fmt.Sprintf("%d of %d replicas updated", d.Status.UpdatedReplicas, desired))
	}
	if d.Status.Replicas > d.Status.UpdatedReplicas {
		return rollingOut(fmt.Sprintf("%d old replicas pending termination", d.Status.Replicas-d.Status.UpdatedReplicas))
	}
	if d.Status.AvailableReplicas < desired {
		return rollingOut(fmt.Sprintf("%d of %d updated replicas available", d.Status.AvailableReplicas, desired))
	}
	return Progress{Complete: true, Reason: kohenv1alpha1.ReasonSynced, Message: "rollout complete"}
}

// StatefulSetProgress evaluates a StatefulSet's rollout, mirroring `kubectl
// rollout status` semantics, partitioned rolling updates included.
func StatefulSetProgress(s *appsv1.StatefulSet) Progress {
	desired := int32(1)
	if s.Spec.Replicas != nil {
		desired = *s.Spec.Replicas
	}
	if s.Status.ObservedGeneration < s.Generation {
		return rollingOut("waiting for the statefulset controller to observe the updated generation")
	}
	updating := desired
	if ru := s.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.Partition != nil {
		updating = max(desired-*ru.Partition, 0)
	}
	if s.Status.UpdatedReplicas < updating {
		return rollingOut(fmt.Sprintf("%d of %d replicas updated", s.Status.UpdatedReplicas, updating))
	}
	if s.Status.ReadyReplicas < desired {
		return rollingOut(fmt.Sprintf("%d of %d replicas ready", s.Status.ReadyReplicas, desired))
	}
	if updating < desired {
		return Progress{Complete: true, Partial: true, Reason: kohenv1alpha1.ReasonSynced,
			Message: fmt.Sprintf("partitioned rollout complete: %d of %d replicas updated", updating, desired)}
	}
	if s.Status.UpdateRevision != "" && s.Status.CurrentRevision != s.Status.UpdateRevision {
		return rollingOut("waiting for the updated revision to become current")
	}
	return Progress{Complete: true, Reason: kohenv1alpha1.ReasonSynced, Message: "rollout complete"}
}

// DaemonSetProgress evaluates a DaemonSet's rollout, mirroring `kubectl rollout
// status` semantics.
func DaemonSetProgress(d *appsv1.DaemonSet) Progress {
	desired := d.Status.DesiredNumberScheduled
	if d.Status.ObservedGeneration < d.Generation {
		return rollingOut("waiting for the daemonset controller to observe the updated generation")
	}
	if d.Status.UpdatedNumberScheduled < desired {
		return rollingOut(fmt.Sprintf("%d of %d pods updated", d.Status.UpdatedNumberScheduled, desired))
	}
	if d.Status.NumberAvailable < desired {
		return rollingOut(fmt.Sprintf("%d of %d updated pods available", d.Status.NumberAvailable, desired))
	}
	return Progress{Complete: true, Reason: kohenv1alpha1.ReasonSynced, Message: "rollout complete"}
}

// StampNoRestart records the config version on the workload OBJECT's metadata
// (rollout: none) via SSA of the Kohen-owned annotation, without touching the
// pod template so no restart is triggered (R-VERSION).
func StampNoRestart(ctx context.Context, c client.Client, kind, ns, name, version string) error {
	obj, err := stampObject(kind, ns, name)
	if err != nil {
		return err
	}
	obj.SetAnnotations(map[string]string{kohenv1alpha1.AnnotationConfigSHA: version})
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(StampFieldManager))
}

// ClearStamp retracts the object-metadata config-sha annotation owned by
// StampFieldManager (rollout: none). Unwire uses the wire field manager and
// therefore cannot remove this annotation — finalize MUST call ClearStamp so
// deletion leaves no Kohen stamp behind (R-WIRE.6, R11.3).
func ClearStamp(ctx context.Context, c client.Client, kind, ns, name string) error {
	obj, err := stampObject(kind, ns, name)
	if err != nil {
		return err
	}
	// SSA apply of an empty owned set retracts fields previously owned by
	// StampFieldManager; a missing workload is a no-op.
	existing := obj.DeepCopy()
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.FieldOwner(StampFieldManager))
}

// ObjectStamp returns the workload OBJECT metadata config-sha annotation
// (rollout: none stamp location), or "" if absent / unreadable.
func ObjectStamp(ctx context.Context, c client.Client, kind, ns, name string) (string, error) {
	obj, err := stampObject(kind, ns, name)
	if err != nil {
		return "", err
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj); err != nil {
		return "", err
	}
	return obj.GetAnnotations()[kohenv1alpha1.AnnotationConfigSHA], nil
}

func stampObject(kind, ns, name string) (*unstructured.Unstructured, error) {
	var gvk schema.GroupVersionKind
	switch kind {
	case "Deployment":
		gvk = appsv1.SchemeGroupVersion.WithKind("Deployment")
	case "StatefulSet":
		gvk = appsv1.SchemeGroupVersion.WithKind("StatefulSet")
	case "DaemonSet":
		gvk = appsv1.SchemeGroupVersion.WithKind("DaemonSet")
	default:
		return nil, fmt.Errorf("unsupported workload kind %q", kind)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(ns)
	obj.SetName(name)
	return obj, nil
}
