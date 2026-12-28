// Package controller contains the ConfigSync reconciler (SPEC §7.3, §10): the
// fetch → render → apply → prune → wire → stamp/rollout pipeline with a
// fail-safe (keep last-good on failure, never prune on fetch failure) and a
// finalizer that unwires the workload and prunes owned objects on deletion.
package controller

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
	"github.com/ozimakov/kohen/internal/apply"
	"github.com/ozimakov/kohen/internal/config"
	"github.com/ozimakov/kohen/internal/git"
	"github.com/ozimakov/kohen/internal/manifest"
	"github.com/ozimakov/kohen/internal/metrics"
	"github.com/ozimakov/kohen/internal/redact"
	"github.com/ozimakov/kohen/internal/render"
	"github.com/ozimakov/kohen/internal/rollout"
	"github.com/ozimakov/kohen/internal/secret"
	"github.com/ozimakov/kohen/internal/secret/eso"
	"github.com/ozimakov/kohen/internal/secret/native"
	"github.com/ozimakov/kohen/internal/wire"
)

// FinalizerName gates cleanup of Kohen-owned objects and workload unwiring on
// ConfigSync deletion (SPEC R11.3, R-WIRE.6).
const FinalizerName = "kohen.dev/finalizer"

// progressingRequeue is a short requeue used while a rollout is in progress.
const progressingRequeue = 10 * time.Second

// conflictRequeue retries a status write that lost an optimistic-lock race.
const conflictRequeue = time.Second

// ConfigSyncReconciler reconciles ConfigSync objects.
type ConfigSyncReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	Fetcher  git.Source
	Renderer render.Interface
	Applier  *apply.Applier
	Wirer    *wire.Wirer
	Redactor *redact.Redactor
	Config   *config.Config

	// Resolvers maps a secret backend to its resolver (SPEC §8, S2.2+). Native
	// and ESO resolvers are registered in SetupWithManager; tests may inject a
	// fake.
	Resolvers map[secret.Backend]secret.Resolver

	slots *fetchSlots
}

// +kubebuilder:rbac:groups=kohen.dev,resources=configsyncs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kohen.dev,resources=configsyncs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kohen.dev,resources=configsyncs/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=external-secrets.io,resources=externalsecrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=bitnami.com,resources=sealedsecrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=get;list;watch;patch

// Reconcile runs the ConfigSync pipeline.
func (r *ConfigSyncReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	start := time.Now()
	defer func() { metrics.ReconcileDuration.Observe(time.Since(start).Seconds()) }()

	var cs kohenv1alpha1.ConfigSync
	if err := r.Get(ctx, req.NamespacedName, &cs); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !cs.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &cs)
	}

	if !controllerutil.ContainsFinalizer(&cs, FinalizerName) {
		controllerutil.AddFinalizer(&cs, FinalizerName)
		if err := r.Update(ctx, &cs); err != nil {
			return ctrl.Result{}, err
		}
	}

	if cs.Spec.Suspend {
		return r.suspend(ctx, &cs)
	}

	// Force-sync annotation: clear it so re-setting an identical value re-triggers
	// and callers get a completion signal (SPEC §6.1).
	if _, ok := cs.Annotations[kohenv1alpha1.AnnotationSyncNow]; ok {
		delete(cs.Annotations, kohenv1alpha1.AnnotationSyncNow)
		if err := r.Update(ctx, &cs); err != nil {
			return ctrl.Result{}, err
		}
		r.event(&cs, corev1.EventTypeNormal, "SyncNow", "processed force-sync annotation")
	}

	before := cs.Status.DeepCopy()
	result, syncErr := r.sync(ctx, &cs)

	recordReconcileResult(&cs)
	if equality.Semantic.DeepEqual(before, &cs.Status) {
		return result, syncErr
	}

	if err := r.Status().Update(ctx, &cs); err != nil {
		if apierrors.IsConflict(err) {
			// Lost a race with a concurrent write: retry promptly on fresh state.
			return ctrl.Result{RequeueAfter: conflictRequeue}, nil
		}
		log.Error(err, "updating status")
		return ctrl.Result{}, err
	}
	return result, syncErr
}

// suspend records that spec.suspend is set and does nothing else. There is no
// requeue: clearing the field triggers a reconcile.
func (r *ConfigSyncReconciler) suspend(ctx context.Context, cs *kohenv1alpha1.ConfigSync) (ctrl.Result, error) {
	before := cs.Status.DeepCopy()
	cs.Status.ObservedGeneration = cs.Generation
	r.setReady(cs, metav1.ConditionUnknown, kohenv1alpha1.ReasonSuspended, "syncing is suspended (spec.suspend)")
	metrics.Degraded.WithLabelValues(cs.Namespace, cs.Name).Set(0)
	if equality.Semantic.DeepEqual(before, &cs.Status) {
		return ctrl.Result{}, nil
	}
	r.event(cs, corev1.EventTypeNormal, kohenv1alpha1.ReasonSuspended, "syncing suspended")
	return ctrl.Result{}, r.Status().Update(ctx, cs)
}

// sync executes the pipeline, mutating cs.Status. It returns a retryable error
// only for transient failures that should trigger controller-runtime backoff.
func (r *ConfigSyncReconciler) sync(ctx context.Context, cs *kohenv1alpha1.ConfigSync) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if r.Redactor != nil {
		r.Redactor.Add(git.URLSecrets(cs.Spec.Source.URL)...)
	}
	releaseSlot, ok := r.slots.acquire(git.URLHost(cs.Spec.Source.URL), cs.Namespace)
	if !ok {
		return ctrl.Result{RequeueAfter: slotRetry()}, nil
	}
	defer releaseSlot()
	cs.Status.ObservedGeneration = cs.Generation
	steady := ctrl.Result{RequeueAfter: cs.Spec.SyncInterval()}

	// R-SINGLETON: at most one ConfigSync per workload.
	if other, err := r.singletonConflict(ctx, cs); err != nil {
		return ctrl.Result{}, fmt.Errorf("checking for another ConfigSync on the workload: %w", err)
	} else if other != "" {
		msg := fmt.Sprintf("workload %s/%s is already targeted by ConfigSync %q",
			cs.Spec.WorkloadRef.Kind, cs.Spec.WorkloadRef.Name, other)
		setCondition(cs, kohenv1alpha1.ConditionWorkloadWired, metav1.ConditionFalse, kohenv1alpha1.ReasonSingletonViolation, msg)
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, msg)
		r.event(cs, corev1.EventTypeWarning, kohenv1alpha1.ReasonSingletonViolation, msg)
		return steady, nil
	}

	// Credentials (R-AUTH.6, R8.3).
	cred, err := r.loadCredential(ctx, cs)
	if err != nil {
		metrics.FetchErrors.WithLabelValues(kohenv1alpha1.ReasonAuthFailed).Inc()
		setCondition(cs, kohenv1alpha1.ConditionFetched, metav1.ConditionFalse, kohenv1alpha1.ReasonAuthFailed, r.redactMsg(err.Error()))
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, "credential error")
		r.event(cs, corev1.EventTypeWarning, kohenv1alpha1.ReasonAuthFailed, err.Error())
		return ctrl.Result{}, err
	}

	// Fetch (never prune on failure — keep last-good).
	fetchStart := time.Now()
	res, err := r.Fetcher.Fetch(ctx, git.Reference{
		URL:       cs.Spec.Source.URL,
		Ref:       cs.Spec.Source.Ref,
		Path:      cs.Spec.Path,
		BasePaths: cs.Spec.BasePaths,
	}, cred)
	releaseSlot()
	metrics.FetchDuration.Observe(time.Since(fetchStart).Seconds())
	if err != nil {
		reason := gitConditionReason(err)
		metrics.FetchErrors.WithLabelValues(reason).Inc()
		setCondition(cs, kohenv1alpha1.ConditionFetched, metav1.ConditionFalse, reason, r.redactMsg(err.Error()))
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, "fetch failed, serving last-good")
		r.event(cs, corev1.EventTypeWarning, reason, err.Error())
		return ctrl.Result{}, err
	}
	defer func() {
		if cerr := res.Cleanup(); cerr != nil {
			log.V(1).Info("cleanup checkout", "error", cerr.Error())
		}
	}()
	cs.Status.SourceCommit = res.Commit
	setCondition(cs, kohenv1alpha1.ConditionFetched, metav1.ConditionTrue, kohenv1alpha1.ReasonSynced,
		"fetched commit "+rollout.ShortCommit(res.Commit))

	// Render (keep last-good on failure).
	rendered, err := r.Renderer.Render(res.Dir)
	if err != nil {
		reason := renderConditionReason(err)
		metrics.RenderErrors.WithLabelValues(reason).Inc()
		setCondition(cs, kohenv1alpha1.ConditionRendered, metav1.ConditionFalse, reason, r.redactMsg(err.Error()))
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, "render failed, serving last-good")
		r.event(cs, corev1.EventTypeWarning, reason, err.Error())
		return steady, nil
	}
	setCondition(cs, kohenv1alpha1.ConditionRendered, metav1.ConditionTrue, kohenv1alpha1.ReasonSynced,
		fmt.Sprintf("rendered %d keys (%d bytes)", len(rendered.Data)+len(rendered.BinaryData), rendered.TotalBytes))

	// Apply the ConfigMap (fully owned, SSA).
	cmName := cs.Spec.ConfigMapName()
	if err := r.Applier.Apply(ctx, cs, buildConfigMap(cs, cmName, rendered)); err != nil {
		reason := applyConditionReason(err)
		metrics.ApplyTotal.WithLabelValues("error").Inc()
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, r.redactMsg(err.Error()))
		r.event(cs, corev1.EventTypeWarning, reason, err.Error())
		if reason == string(apply.ReasonAlreadyExistsNotOwned) {
			return steady, nil // terminal until the user resolves the conflict
		}
		return ctrl.Result{}, err
	}
	metrics.ApplyTotal.WithLabelValues("success").Inc()
	// Success apply/prune are continuous every reconcile; surface them via
	// metrics + conditions. Events fire on failures, stamps/rollouts, secret
	// resolution transitions, and finalizer cleanup (R13.4) to avoid spam.

	// Apply-if-present secret manifests (ExternalSecrets, SealedSecrets) from git, owned and
	// subject to the guard rails (§8.2, R8.8, R-AUTH.4). This
	// precedes resolution so the ESO backend can observe applied objects; a
	// guard-rail violation fails closed.
	manifests := r.applyManifests(ctx, cs, res.Dir)
	if manifests.pending {
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonProgressing, "waiting for a secret manifest, serving last-good")
		return ctrl.Result{RequeueAfter: progressingRequeue}, nil
	}
	if !manifests.ok {
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, "secret manifest apply failed, serving last-good")
		if manifests.terminal {
			return steady, nil // terminal until the user fixes the manifest/guard violation
		}
		return ctrl.Result{}, manifests.err
	}

	// Resolve secret references (§8). Secrets gate advancing to the new config
	// version: fail closed on first resolution, fail safe on a transient
	// backend outage with a prior good version (R8.9), bounded by
	// maxDegradedDuration (R8.11).
	now := time.Now()
	priorSecretsReason := conditionReason(cs, kohenv1alpha1.ConditionSecretsReady)
	decision, backing := r.resolveSecrets(ctx, cs, now)
	newSecretsReason := conditionReason(cs, kohenv1alpha1.ConditionSecretsReady)
	if newSecretsReason != priorSecretsReason {
		// R13.4: emit an event on every SecretsReady reason transition.
		evtType := corev1.EventTypeNormal
		if !decision.AllReady {
			evtType = corev1.EventTypeWarning
		}
		r.event(cs, evtType, newSecretsReason, decision.Message)
	}
	if !decision.AllReady {
		if decision.MaxDegradedExceeded && priorSecretsReason != kohenv1alpha1.ReasonMaxDegradedExceeded {
			// Count once on entry to the state (R8.11). The transition event
			// above already covers the user-visible signal.
			metrics.MaxDegradedExceededTotal.Inc()
		}
		// Keep last-good: do not wire secret surfaces or stamp the new version.
		cs.Status.RolloutInProgress = false
		r.setReady(cs, metav1.ConditionFalse, decision.ReadyReason, r.redactMsg(decision.Message))
		return ctrl.Result{RequeueAfter: progressingRequeue}, nil
	}

	// Version and workload wiring / stamping. Env-surfaced secret tokens fold
	// into the config version so their rotation triggers a rollout (R-CONS,
	// R8.5); file-surfaced rotation does not.
	desired := rollout.Version(res.Commit, rollout.ContentHash(rendered.Data, rendered.BinaryData), decision.EnvTokens)
	cs.Status.ConfigVersion = desired
	files, envs := secretSurfaces(cs, backing)
	outcome := r.wireAndStamp(ctx, cs, desired, wire.Spec{
		ConfigMap:   cmName,
		SecretFiles: files,
		SecretEnv:   envs,
	})
	metrics.SetConfigVersion(cs.Namespace, cs.Name, cs.Status.ConfigVersion)

	// Only once the workload is actually wired for this version do the resolved
	// references count as established (R8.9): a resolution that never reached
	// the workload must still fail closed on a later outage.
	released := false
	if outcome.wired {
		markSecretsEstablished(cs)
		if released, err = r.releasePreviousWorkloads(ctx, cs); err != nil {
			r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, r.redactMsg("unwiring the previous workload: "+err.Error()))
			return ctrl.Result{}, err
		}
	}

	// Prune only once no pod needs the replaced objects: pods of the previous
	// version still mount them, here and on a workload this sync left (R8.8,
	// R-SAFE).
	if outcome.settled && released {
		if err := r.prune(ctx, cs, cmName, manifests.applied); err != nil {
			r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, r.redactMsg(err.Error()))
			return ctrl.Result{}, err
		}
	}

	// Overall readiness.
	r.computeReady(cs)
	if outcome.wired && !outcome.complete {
		return ctrl.Result{RequeueAfter: progressingRequeue}, nil
	}
	return steady, nil
}

// prune deletes owned ConfigMaps and secret manifests that are no longer desired.
func (r *ConfigSyncReconciler) prune(ctx context.Context, cs *kohenv1alpha1.ConfigSync, cmName string, manifests map[string][]string) error {
	err := r.Applier.Prune(ctx, cs, configMapList(), cmName)
	if err == nil {
		// One that left git while secretRefs still names it stays: deleting it
		// would take the Secret away from the pods that use it.
		keep := maps.Clone(manifests)
		for _, ref := range cs.Spec.SecretRefs {
			switch {
			case ref.Backend == kohenv1alpha1.BackendExternalSecret && ref.ExternalSecret != nil:
				keep[manifest.ExternalSecretKind] = append(keep[manifest.ExternalSecretKind], ref.ExternalSecret.Name)
			case ref.Backend == kohenv1alpha1.BackendNativeSecret && ref.NativeSecret != nil:
				// A SealedSecret and its Secret share the name.
				keep[manifest.SealedSecretKind] = append(keep[manifest.SealedSecretKind], ref.NativeSecret.Name)
			}
		}
		err = r.pruneManifests(ctx, cs, keep)
	}
	if err != nil {
		metrics.PruneTotal.WithLabelValues("error").Inc()
		r.event(cs, corev1.EventTypeWarning, "PruneFailed", err.Error())
		return err
	}
	metrics.PruneTotal.WithLabelValues("success").Inc()
	return nil
}

// configMapList lists ConfigMaps without their contents.
func configMapList() *metav1.PartialObjectMetadataList {
	l := &metav1.PartialObjectMetadataList{}
	l.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMapList"))
	return l
}

// wireOutcome is the result of wiring and stamping the workload.
type wireOutcome struct {
	// wired: the workload carries the desired wiring and stamp.
	wired bool
	// complete: nothing is left to wait for in the sync's rollout mode.
	complete bool
	// settled: every pod already runs the desired wiring, in either mode.
	settled bool
}

// wireAndStamp converges the workload onto spec and stamps the version per
// rollout mode, setting WorkloadWired and RolloutComplete. Object sync continues
// even when the workload cannot be wired.
//
// The stamped version is kept when it already identifies the same config and
// secrets as desired (rollout.Effective); status.configVersion follows it. When
// the workload already carries exactly the desired wiring and version there is
// **no workload write** (R-ROLLOUT.2, T3, A3).
func (r *ConfigSyncReconciler) wireAndStamp(ctx context.Context, cs *kohenv1alpha1.ConfigSync, desired string, spec wire.Spec) wireOutcome {
	auto := cs.Spec.Rollout != kohenv1alpha1.RolloutNone
	spec.Kind, spec.Name, spec.Namespace = cs.Spec.WorkloadRef.Kind, cs.Spec.WorkloadRef.Name, cs.Namespace
	spec.Container = cs.Spec.Wiring.Container
	spec.MountPath = cs.Spec.Wiring.MountPath
	if spec.MountPath == "" {
		spec.MountPath = "/etc/kohen/config"
	}

	live, err := r.Wirer.Get(ctx, spec.Kind, spec.Namespace, spec.Name)
	if err != nil {
		return r.wiringFailed(cs, wireConditionReason(err), err.Error())
	}
	state, err := inspectWorkload(spec.Kind, live)
	if err != nil {
		return r.wiringFailed(cs, kohenv1alpha1.ReasonDegraded, err.Error())
	}
	// Strategy guards apply only when the rollout is pod-template driven
	// (R-ROLLOUT.5); rollout: none never triggers a restart on a config change.
	if auto && state.unsupported != "" {
		return r.wiringFailed(cs, kohenv1alpha1.ReasonUnsupportedStrategy, state.unsupported)
	}

	// The pod template carries the stamp in auto mode. In none mode a stamp left
	// from auto mode is kept as is: removing it would restart the pods.
	stamp := live.ObjectStamp()
	if auto {
		stamp = live.TemplateStamp()
	}
	version := rollout.Effective(stamp, desired)
	cs.Status.ConfigVersion = version
	spec.ConfigSHA = live.TemplateStamp()
	if auto {
		spec.ConfigSHA = version
	}

	rewired := !live.InSync(spec)
	if rewired {
		if err := r.Wirer.Wire(ctx, spec); err != nil {
			return r.wiringFailed(cs, wireConditionReason(err), err.Error())
		}
	}
	setCondition(cs, kohenv1alpha1.ConditionWorkloadWired, metav1.ConditionTrue, kohenv1alpha1.ReasonSynced, "owned fields merged")

	progress := state.progress
	if rewired {
		// Progress was read before the write, so it describes the old template.
		progress = rollout.Progress{Reason: kohenv1alpha1.ReasonRollingOut, Message: "waiting for the workload controller to observe the new version"}
	}
	out := wireOutcome{wired: true, complete: progress.Complete, settled: progress.Complete && !progress.Partial}

	if !auto {
		out.complete = true
		if stamp != version {
			if err := rollout.StampNoRestart(ctx, r.Client, spec.Kind, spec.Namespace, spec.Name, version); err != nil {
				setCondition(cs, kohenv1alpha1.ConditionRolloutComplete, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, r.redactMsg(err.Error()))
				cs.Status.RolloutInProgress = false
				return wireOutcome{wired: true}
			}
			r.event(cs, corev1.EventTypeNormal, "Stamped", "config version "+version+" stamped (rollout: none)")
		} else {
			metrics.RolloutsSkipped.Inc()
		}
		cs.Status.WorkloadVersion = version
		cs.Status.RolloutInProgress = false
		setCondition(cs, kohenv1alpha1.ConditionRolloutComplete, metav1.ConditionTrue, kohenv1alpha1.ReasonSynced, "rollout disabled (none)")
		return out
	}

	// Drop an object-level stamp left from none mode so only one is authoritative.
	if live.ObjectStamp() != "" {
		if err := rollout.ClearStamp(ctx, r.Client, spec.Kind, spec.Namespace, spec.Name); err != nil {
			return r.wiringFailed(cs, kohenv1alpha1.ReasonDegraded, err.Error())
		}
	}
	switch {
	case stamp != version:
		metrics.RolloutsTriggered.Inc()
		r.event(cs, corev1.EventTypeNormal, "RolloutTriggered", "config version "+version+" stamped")
	case rewired:
		metrics.RolloutsTriggered.Inc()
		r.event(cs, corev1.EventTypeNormal, "Rewired", "workload wiring updated at config version "+version)
	default:
		metrics.RolloutsSkipped.Inc()
	}
	cs.Status.WorkloadVersion = version
	cs.Status.RolloutInProgress = !progress.Complete
	if progress.Reason == kohenv1alpha1.ReasonProgressDeadlineExceeded &&
		conditionReason(cs, kohenv1alpha1.ConditionRolloutComplete) != progress.Reason {
		metrics.ProgressDeadlineExceeded.Inc() // once per stuck rollout, not per poll
	}
	status := metav1.ConditionFalse
	if progress.Complete {
		status = metav1.ConditionTrue
	}
	setCondition(cs, kohenv1alpha1.ConditionRolloutComplete, status, progress.Reason, progress.Message)
	return out
}

// wiringFailed records a WorkloadWired failure.
func (r *ConfigSyncReconciler) wiringFailed(cs *kohenv1alpha1.ConfigSync, reason, msg string) wireOutcome {
	setCondition(cs, kohenv1alpha1.ConditionWorkloadWired, metav1.ConditionFalse, reason, r.redactMsg(msg))
	cs.Status.RolloutInProgress = false
	metrics.WireErrors.WithLabelValues(knownWireReason(reason)).Inc()
	r.event(cs, corev1.EventTypeWarning, reason, msg)
	return wireOutcome{}
}

// workloadState is what the reconciler needs to know about a workload.
type workloadState struct {
	// unsupported explains why a version stamp cannot drive this workload's
	// rollout; empty when it can (R-ROLLOUT.5).
	unsupported string
	progress    rollout.Progress
}

func inspectWorkload(kind string, live *wire.Live) (workloadState, error) {
	var st workloadState
	switch kind {
	case "StatefulSet":
		var ss appsv1.StatefulSet
		if err := live.Into(&ss); err != nil {
			return st, err
		}
		_, st.unsupported = rollout.StatefulSetSupported(&ss)
		st.progress = rollout.StatefulSetProgress(&ss)
	case "DaemonSet":
		var ds appsv1.DaemonSet
		if err := live.Into(&ds); err != nil {
			return st, err
		}
		_, st.unsupported = rollout.DaemonSetSupported(&ds)
		st.progress = rollout.DaemonSetProgress(&ds)
	default:
		var dp appsv1.Deployment
		if err := live.Into(&dp); err != nil {
			return st, err
		}
		_, st.unsupported = rollout.DeploymentSupported(&dp)
		st.progress = rollout.DeploymentProgress(&dp)
	}
	return st, nil
}

// releasePreviousWorkloads unwires the workloads this sync targeted before
// spec.workloadRef changed, and reports whether none of them needs this sync's
// objects any more. It runs only after the new target is wired, so a mistyped
// workloadRef never strips a running workload of its config.
func (r *ConfigSyncReconciler) releasePreviousWorkloads(ctx context.Context, cs *kohenv1alpha1.ConfigSync) (bool, error) {
	wired := []kohenv1alpha1.WorkloadReference{cs.Spec.WorkloadRef}
	var firstErr error
	for _, ref := range cs.Status.WiredWorkloads {
		if ref == cs.Spec.WorkloadRef {
			continue
		}
		done, err := r.releaseWorkload(ctx, cs, ref)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if !done {
			wired = append(wired, ref)
		}
	}
	cs.Status.WiredWorkloads = wired
	return len(wired) == 1, firstErr
}

// releaseWorkload unwires one previous workload and reports whether its pods have
// all been replaced since.
func (r *ConfigSyncReconciler) releaseWorkload(ctx context.Context, cs *kohenv1alpha1.ConfigSync, ref kohenv1alpha1.WorkloadReference) (bool, error) {
	live, err := r.Wirer.Get(ctx, ref.Kind, cs.Namespace, ref.Name)
	if reason, _ := wire.ReasonOf(err); reason == wire.ReasonWorkloadNotFound {
		return true, nil
	} else if err != nil {
		return false, err
	}
	other, err := r.otherSyncOn(ctx, cs, ref)
	if err != nil {
		return false, err
	}
	switch {
	case other == nil && live.Wired():
		// The rollout this starts is checked on a later reconcile.
		return false, r.unwire(ctx, cs, ref)
	case other != nil && !slices.Contains(other.Status.WiredWorkloads, ref):
		// The workload still carries this sync's wiring. Hand over only if the
		// successor waits for exactly that: the name of a ConfigMap owned here.
		return r.blocksConfigMapOf(ctx, cs, other)
	}
	state, err := inspectWorkload(ref.Kind, live)
	if err != nil {
		return false, err
	}
	return state.progress.Complete && !state.progress.Partial, nil
}

// blocksConfigMapOf reports whether other has rendered its config but cannot apply
// it because cs still owns a ConfigMap of that name that it no longer wants.
func (r *ConfigSyncReconciler) blocksConfigMapOf(ctx context.Context, cs, other *kohenv1alpha1.ConfigSync) (bool, error) {
	name := other.Spec.ConfigMapName()
	if name == cs.Spec.ConfigMapName() || !conditionTrue(other, kohenv1alpha1.ConditionRendered) {
		return false, nil
	}
	cm := &metav1.PartialObjectMetadata{}
	cm.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
	if err := r.Get(ctx, client.ObjectKey{Namespace: cs.Namespace, Name: name}, cm); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return metav1.IsControlledBy(cm, cs), nil
}

// otherSyncOn returns another live ConfigSync that targets ref, or nil.
func (r *ConfigSyncReconciler) otherSyncOn(ctx context.Context, cs *kohenv1alpha1.ConfigSync, ref kohenv1alpha1.WorkloadReference) (*kohenv1alpha1.ConfigSync, error) {
	var list kohenv1alpha1.ConfigSyncList
	if err := r.List(ctx, &list, client.InNamespace(cs.Namespace)); err != nil {
		return nil, err
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name != cs.Name && other.DeletionTimestamp.IsZero() && other.Spec.WorkloadRef == ref {
			return other, nil
		}
	}
	return nil, nil
}

// unwire retracts Kohen's fields and both version stamps from a workload.
func (r *ConfigSyncReconciler) unwire(ctx context.Context, cs *kohenv1alpha1.ConfigSync, ref kohenv1alpha1.WorkloadReference) error {
	if err := r.Wirer.Unwire(ctx, ref.Kind, cs.Namespace, ref.Name); err != nil {
		return err
	}
	// Unwire uses field manager "kohen" and cannot retract the object-level stamp
	// owned by "kohen-stamp" (rollout: none). Clear it explicitly.
	if err := rollout.ClearStamp(ctx, r.Client, ref.Kind, cs.Namespace, ref.Name); err != nil {
		return err
	}
	r.event(cs, corev1.EventTypeNormal, "Unwired", fmt.Sprintf("retracted owned fields and stamps from %s %q", ref.Kind, ref.Name))
	return nil
}

// finalize unwires the workload and prunes owned objects, then drops the
// finalizer (R11.3, R-WIRE.6).
func (r *ConfigSyncReconciler) finalize(ctx context.Context, cs *kohenv1alpha1.ConfigSync) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cs, FinalizerName) {
		return ctrl.Result{}, nil
	}
	// Unwire the target, and any earlier one a workloadRef change left wired,
	// except where another live ConfigSync targets the workload: the field manager
	// is shared, so that would remove the other sync's fields, whether it is the
	// incumbent or the successor (R-WIRE.6, R-SINGLETON).
	refs := append([]kohenv1alpha1.WorkloadReference{cs.Spec.WorkloadRef}, cs.Status.WiredWorkloads...)
	for i, ref := range refs {
		if slices.Contains(refs[:i], ref) {
			continue
		}
		other, err := r.otherSyncOn(ctx, cs, ref)
		if err != nil {
			return ctrl.Result{}, err
		}
		if other != nil {
			continue
		}
		if err := r.unwire(ctx, cs, ref); err != nil {
			return ctrl.Result{}, err
		}
	}
	// Prune is owner-scoped, so it only removes this sync's own ConfigMaps.
	if err := r.Applier.Prune(ctx, cs, configMapList()); err != nil {
		return ctrl.Result{}, err
	}
	r.event(cs, corev1.EventTypeNormal, "Pruned", "removed owned ConfigMaps")
	// Prune this sync's applied secret manifests (ExternalSecrets), across the
	// candidate API versions (R8.8, R-WIRE.6). ESO deletes the target Secret it
	// created when the ExternalSecret is removed.
	if err := r.pruneManifests(ctx, cs, nil); err != nil {
		return ctrl.Result{}, err
	}
	// Drop per-object metric series so deleted syncs don't leak time series.
	metrics.ClearConfigSync(cs.Namespace, cs.Name)
	controllerutil.RemoveFinalizer(cs, FinalizerName)
	if err := r.Update(ctx, cs); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// singletonConflict returns the name of another live ConfigSync that targets the
// same workload and wins over cs, or "" if there is none. Only the loser (the
// newer sync) is reported in conflict, so the incumbent keeps reconciling (SPEC
// R-SINGLETON, §10).
func (r *ConfigSyncReconciler) singletonConflict(ctx context.Context, cs *kohenv1alpha1.ConfigSync) (string, error) {
	var list kohenv1alpha1.ConfigSyncList
	if err := r.List(ctx, &list, client.InNamespace(cs.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == cs.Name || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if other.Spec.WorkloadRef == cs.Spec.WorkloadRef && winsOver(other, cs) {
			return other.Name, nil
		}
	}
	return "", nil
}

// winsOver returns whether a should own a shared workload in preference to b:
// the older ConfigSync wins; ties break on name for determinism.
func winsOver(a, b *kohenv1alpha1.ConfigSync) bool {
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.Name < b.Name
	}
	return a.CreationTimestamp.Before(&b.CreationTimestamp)
}

// computeReady derives the overall Ready condition from the sub-conditions.
func (r *ConfigSyncReconciler) computeReady(cs *kohenv1alpha1.ConfigSync) {
	for _, t := range []string{
		kohenv1alpha1.ConditionFetched,
		kohenv1alpha1.ConditionRendered,
		kohenv1alpha1.ConditionManifestsApplied,
		kohenv1alpha1.ConditionSecretsReady,
		kohenv1alpha1.ConditionWorkloadWired,
	} {
		if !conditionTrue(cs, t) {
			r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, t+" is not satisfied")
			return
		}
	}
	if !conditionTrue(cs, kohenv1alpha1.ConditionRolloutComplete) {
		// A stuck rollout (ProgressDeadlineExceeded) is degraded, not merely
		// progressing — so the degraded gauge reflects it (R10.2, R13.1).
		if conditionReason(cs, kohenv1alpha1.ConditionRolloutComplete) == kohenv1alpha1.ReasonProgressDeadlineExceeded {
			r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonDegraded, "rollout progress deadline exceeded")
			return
		}
		r.setReady(cs, metav1.ConditionFalse, kohenv1alpha1.ReasonProgressing, "rollout in progress")
		return
	}
	r.setReady(cs, metav1.ConditionTrue, kohenv1alpha1.ReasonSynced, "config version "+cs.Status.ConfigVersion+" applied and rolled out")
}

func (r *ConfigSyncReconciler) setReady(cs *kohenv1alpha1.ConfigSync, status metav1.ConditionStatus, reason, msg string) {
	setCondition(cs, kohenv1alpha1.ConditionReady, status, reason, msg)
}

func (r *ConfigSyncReconciler) event(cs *kohenv1alpha1.ConfigSync, eventType, reason, msg string) {
	if r.Recorder != nil {
		r.Recorder.Event(cs, eventType, reason, truncate(r.redactMsg(msg)))
	}
}

func conditionTrue(cs *kohenv1alpha1.ConfigSync, condType string) bool {
	for _, c := range cs.Status.Conditions {
		if c.Type == condType {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

// conditionReason returns the reason of a condition, or "" if absent.
func conditionReason(cs *kohenv1alpha1.ConfigSync, condType string) string {
	if c := findCondition(cs, condType); c != nil {
		return c.Reason
	}
	return ""
}

// SetupWithManager wires defaults and registers the reconciler.
func (r *ConfigSyncReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Scheme == nil {
		r.Scheme = mgr.GetScheme()
	}
	if r.Config == nil {
		r.Config = config.Default()
	}
	if r.Redactor == nil {
		r.Redactor = redact.New()
	}
	if r.Applier == nil {
		r.Applier = apply.New(r.Client, r.Scheme)
	}
	if r.Wirer == nil {
		r.Wirer = wire.New(r.Client)
	}
	if r.Renderer == nil {
		r.Renderer = render.New(render.Options{})
	}
	if r.Resolvers == nil {
		// Register both v1 backends: native Secret (S2.3) and ESO ExternalSecret
		// (S2.4). An unregistered backend resolves to BackendNotReady, failing
		// closed rather than silently wiring nothing. Resolvers read via the
		// uncached API reader so arbitrary referenced objects can be read on
		// demand without caching all Secret material (TM8, T6).
		reader := mgr.GetAPIReader()
		r.Resolvers = map[secret.Backend]secret.Resolver{
			secret.BackendNativeSecret:   native.New(reader),
			secret.BackendExternalSecret: eso.New(reader),
		}
	}
	if r.Fetcher == nil {
		// Wire a real resolver so hostname-based SSRF is guarded, not only
		// IP-literal hosts (R-AUTH.7 / TM5).
		r.Fetcher = git.NewClient(git.Options{
			AllowList: r.Config.SourceAllowList,
			Resolver:  net.DefaultResolver,
			// Dedup clones by repo+commit across syncs and poll cycles (T10).
			CacheTTL: git.DefaultFetchCacheTTL,
			Timeout:  r.Config.GitTimeout.Duration,
		})
	}
	r.slots = newFetchSlots(r.Config.MaxConcurrentReconciles)
	return ctrl.NewControllerManagedBy(mgr).
		// Ignore our own status writes: reacting to them would defeat the retry
		// backoff whenever an error message differs between attempts.
		For(&kohenv1alpha1.ConfigSync{}, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Owns(&corev1.ConfigMap{}, builder.OnlyMetadata).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.mapWorkload("Deployment")), builder.OnlyMetadata).
		Watches(&appsv1.StatefulSet{}, handler.EnqueueRequestsFromMapFunc(r.mapWorkload("StatefulSet")), builder.OnlyMetadata).
		Watches(&appsv1.DaemonSet{}, handler.EnqueueRequestsFromMapFunc(r.mapWorkload("DaemonSet")), builder.OnlyMetadata).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.mapSecret)).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.Config.MaxConcurrentReconciles,
			RateLimiter:             retryLimiter(),
		}).
		Named("configsync").
		Complete(r)
}

// mapSecret maps a changed Secret back to the ConfigSync(s) that reference it,
// so a rotation triggers a prompt reconcile rather than waiting for the poll
// interval (SPEC §6.1, T10). It matches git-credential Secrets
// (spec.source.authSecretRef) as well as backing secret references
// (spec.secretRefs — native Secrets and ESO target Secrets, which share the
// ExternalSecret's name by default).
//
// Note: the manager's Secret cache is deliberately restricted to
// git-credential-labeled Secrets (main.go, TM8/T6), so this watch only fires
// for those. Rotation of referenced native/ESO Secrets is detected on the poll
// interval instead — Kohen never caches non-credential Secret material.
func (r *ConfigSyncReconciler) mapSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	var list kohenv1alpha1.ConfigSyncList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	name := obj.GetName()
	var reqs []reconcile.Request
	for i := range list.Items {
		cs := &list.Items[i]
		if references(cs, name) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cs)})
		}
	}
	return reqs
}

// references reports whether cs points at a Secret named name via its git
// credential or any of its secret references.
func references(cs *kohenv1alpha1.ConfigSync, name string) bool {
	if ref := cs.Spec.Source.AuthSecretRef; ref != nil && ref.Name == name {
		return true
	}
	for j := range cs.Spec.SecretRefs {
		if cs.Spec.SecretRefs[j].SecretName() == name {
			return true
		}
	}
	return false
}

// mapWorkload maps a changed workload back to the ConfigSync(s) targeting it, so
// rollout progress and drift (e.g. another manager stripping Kohen's fields) are
// reconciled promptly rather than only on the poll interval.
func (r *ConfigSyncReconciler) mapWorkload(kind string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		var list kohenv1alpha1.ConfigSyncList
		if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		var reqs []reconcile.Request
		for i := range list.Items {
			cs := &list.Items[i]
			if cs.Spec.WorkloadRef.Kind == kind && cs.Spec.WorkloadRef.Name == obj.GetName() {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cs)})
			}
		}
		return reqs
	}
}

// recordReconcileResult exports the reconcile outcome and degraded gauge.
func recordReconcileResult(cs *kohenv1alpha1.ConfigSync) {
	result := "degraded"
	degraded := 1.0
	if c := findCondition(cs, kohenv1alpha1.ConditionReady); c != nil {
		switch {
		case c.Status == metav1.ConditionTrue:
			result, degraded = "synced", 0
		case c.Reason == kohenv1alpha1.ReasonProgressing:
			result, degraded = "progressing", 0
		}
	}
	metrics.ReconcileTotal.WithLabelValues(result).Inc()
	metrics.Degraded.WithLabelValues(cs.Namespace, cs.Name).Set(degraded)
}

func findCondition(cs *kohenv1alpha1.ConfigSync, condType string) *metav1.Condition {
	for i := range cs.Status.Conditions {
		if cs.Status.Conditions[i].Type == condType {
			return &cs.Status.Conditions[i]
		}
	}
	return nil
}
