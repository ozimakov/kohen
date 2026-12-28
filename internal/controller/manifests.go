package controller

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
	"github.com/ozimakov/kohen/internal/apply"
	"github.com/ozimakov/kohen/internal/manifest"
)

// externalSecretPruneVersions are the ExternalSecret API versions Kohen lists
// when pruning removed manifests. Both are tried (tolerating unserved ones) so
// pruning works whether a cluster serves ESO v1, v1beta1, or both.
var externalSecretPruneVersions = []string{"v1", "v1beta1"}

var sealedSecretGVK = schema.GroupVersionKind{Group: manifest.SealedSecretsGroup, Version: "v1alpha1", Kind: manifest.SealedSecretKind}

// manifestOutcome reports the result of the apply-if-present engine to the
// caller so it can decide whether to fail closed terminally (a config/guard
// error the user must fix) or requeue (a transient apply failure).
type manifestOutcome struct {
	ok       bool
	terminal bool
	// pending: applied, but another controller has yet to act on an object.
	pending bool
	err     error
	// names of the applied objects by kind, to keep when pruning.
	applied map[string][]string
}

// applyManifests applies recognized secret manifests (ExternalSecrets, SealedSecrets) found in
// the config tree as Kohen-owned objects (SPEC §8.2, R8.8). Guard rails (R-AUTH.4/R-AUTH.5) reject
// disallowed kinds, cross-namespace targets, and non-allow-listed secret
// stores, failing closed. It sets the ManifestsApplied condition.
func (r *ConfigSyncReconciler) applyManifests(ctx context.Context, cs *kohenv1alpha1.ConfigSync, dir string) manifestOutcome {
	objs, err := manifest.Load(dir)
	if err != nil {
		msg := r.redactMsg(err.Error())
		setCondition(cs, kohenv1alpha1.ConditionManifestsApplied, metav1.ConditionFalse, kohenv1alpha1.ReasonManifestInvalid, msg)
		r.event(cs, corev1.EventTypeWarning, kohenv1alpha1.ReasonManifestInvalid, err.Error())
		return manifestOutcome{ok: false, terminal: true}
	}

	// Validate the whole set first (all-or-nothing): a guard violation on any
	// manifest fails closed without partially applying its siblings.
	guard := manifest.Guard{Namespace: cs.Namespace, StoreAllowList: r.storeAllowList()}
	for i := range objs {
		if gerr := guard.Check(objs[i].U); gerr != nil {
			reason := guardConditionReason(gerr)
			msg := fmt.Sprintf("%s (%s)", gerr.Error(), objs[i].Source)
			setCondition(cs, kohenv1alpha1.ConditionManifestsApplied, metav1.ConditionFalse, reason, r.redactMsg(msg))
			r.event(cs, corev1.EventTypeWarning, reason, msg)
			return manifestOutcome{ok: false, terminal: true}
		}
	}

	applied := map[string][]string{}
	for i := range objs {
		u := objs[i].U
		// Namespace locality: default the (allowed) empty namespace to the
		// ConfigSync's so the owned object is created in-namespace (R-AUTH.5).
		if u.GetNamespace() == "" {
			u.SetNamespace(cs.Namespace)
		}
		if aerr := r.Applier.Apply(ctx, cs, u); aerr != nil {
			reason := kohenv1alpha1.ReasonManifestApplyFailed
			terminal := false
			if ar, ok := apply.ReasonOf(aerr); ok && ar == apply.ReasonAlreadyExistsNotOwned {
				// A pre-existing, un-owned object: terminal until the user
				// resolves it (no adoption, R8.8).
				terminal = true
			}
			setCondition(cs, kohenv1alpha1.ConditionManifestsApplied, metav1.ConditionFalse, reason, r.redactMsg(aerr.Error()))
			r.event(cs, corev1.EventTypeWarning, reason, aerr.Error())
			return manifestOutcome{ok: false, terminal: terminal, err: aerr}
		}
		applied[u.GetKind()] = append(applied[u.GetKind()], u.GetName())
	}

	for _, name := range applied[manifest.SealedSecretKind] {
		pending, err := r.sealedSecretPending(ctx, cs.Namespace, name)
		if err != nil {
			setCondition(cs, kohenv1alpha1.ConditionManifestsApplied, metav1.ConditionFalse, kohenv1alpha1.ReasonManifestApplyFailed, r.redactMsg(err.Error()))
			return manifestOutcome{err: err}
		}
		if pending != "" {
			msg := fmt.Sprintf("SealedSecret %q: %s", name, pending)
			if conditionReason(cs, kohenv1alpha1.ConditionManifestsApplied) != kohenv1alpha1.ReasonManifestNotReady {
				r.event(cs, corev1.EventTypeWarning, kohenv1alpha1.ReasonManifestNotReady, msg)
			}
			setCondition(cs, kohenv1alpha1.ConditionManifestsApplied, metav1.ConditionFalse, kohenv1alpha1.ReasonManifestNotReady, r.redactMsg(msg))
			return manifestOutcome{pending: true}
		}
	}

	var names []string
	for _, n := range applied {
		names = append(names, n...)
	}
	sort.Strings(names)
	msg := "no secret manifests to apply"
	if len(names) > 0 {
		msg = fmt.Sprintf("applied %d secret manifest(s): %v", len(names), names)
	}
	setCondition(cs, kohenv1alpha1.ConditionManifestsApplied, metav1.ConditionTrue, kohenv1alpha1.ReasonSynced, msg)
	return manifestOutcome{ok: true, applied: applied}
}

// sealedSecretPending explains why the Secret behind a just applied SealedSecret
// is not up to date yet, or returns "". Without this check a workload would roll
// onto the previous Secret first, and a SealedSecret that cannot be decrypted
// would go unnoticed.
func (r *ConfigSyncReconciler) sealedSecretPending(ctx context.Context, ns, name string) (string, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(sealedSecretGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		return "", err
	}
	observed, found, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
	if !found || observed < u.GetGeneration() {
		return "waiting for the Sealed Secrets controller", nil
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		if cm, ok := c.(map[string]any); ok && cm["type"] == "Synced" && cm["status"] == "False" {
			msg, _ := cm["message"].(string)
			return "not unsealed: " + msg, nil
		}
	}
	return "", nil
}

// pruneManifests removes this sync's applied secret manifests that are not in
// keep, a list of names by kind.
func (r *ConfigSyncReconciler) pruneManifests(ctx context.Context, cs *kohenv1alpha1.ConfigSync, keep map[string][]string) error {
	gvks := []schema.GroupVersionKind{sealedSecretGVK}
	for _, v := range externalSecretPruneVersions {
		gvks = append(gvks, schema.GroupVersionKind{Group: manifest.ExternalSecretsGroup, Version: v, Kind: manifest.ExternalSecretKind})
	}
	for _, gvk := range gvks {
		names := keep[gvk.Kind]
		gvk.Kind += "List"
		if err := r.Applier.PruneKind(ctx, cs, gvk, names...); err != nil {
			return err
		}
	}
	return nil
}

// storeAllowList returns the operator's secret-store allow-list (R-AUTH.4).
func (r *ConfigSyncReconciler) storeAllowList() []string {
	if r.Config == nil {
		return nil
	}
	return r.Config.SecretStoreAllowList
}

// guardConditionReason maps a manifest guard-rail rejection to a §11.4 reason.
func guardConditionReason(err error) string {
	reason, _ := manifest.GuardReasonOf(err)
	switch reason {
	case manifest.ReasonKindNotAllowed:
		return kohenv1alpha1.ReasonManifestKindNotAllowed
	case manifest.ReasonNamespaceViolation:
		return kohenv1alpha1.ReasonManifestNamespaceViolation
	case manifest.ReasonStoreNotAllowed:
		return kohenv1alpha1.ReasonStoreNotAllowed
	default:
		return kohenv1alpha1.ReasonManifestInvalid
	}
}
