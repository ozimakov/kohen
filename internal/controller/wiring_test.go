package controller_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
	"github.com/ozimakov/kohen/internal/secret/fake"
	"github.com/ozimakov/kohen/internal/testenv"
)

// finishRollout plays the Deployment controller: every pod runs the current
// template.
func finishRollout(t *testing.T, env *testenv.Env, name string) {
	t.Helper()
	d := getDeploy(t, env, name)
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: d.Generation,
		Replicas:           1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
	}
	if err := env.Client.Status().Update(context.Background(), d); err != nil {
		t.Fatalf("update deployment status: %v", err)
	}
}

func editSpec(t *testing.T, env *testenv.Env, key client.ObjectKey, edit func(*kohenv1alpha1.ConfigSyncSpec)) {
	t.Helper()
	cs := getCS(t, env, key)
	edit(&cs.Spec)
	if err := env.Client.Update(context.Background(), cs); err != nil {
		t.Fatalf("update configsync: %v", err)
	}
}

func configMapExists(t *testing.T, env *testenv.Env, name string) bool {
	t.Helper()
	err := env.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &corev1.ConfigMap{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// TestSpecChangeRewiresAtSameCommit: a wiring edit reaches the workload although
// neither the commit nor the content, and so the version, moved.
func TestSpecChangeRewiresAtSameCommit(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "app")
	key := client.ObjectKeyFromObject(makeConfigSyncWithRefs(t, env, "sync", "app", kohenv1alpha1.RolloutAuto,
		[]kohenv1alpha1.SecretReference{fileRef("tls", "tls-secret", "/etc/tls")}))
	resolver := fake.New().SetReady("tls-secret", "1").SetReady("ca-secret", "1")
	f := &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"}
	r := newReconcilerWithResolver(env, f, resolver)
	reconcileN(t, r, key, 2)
	stamp := podTemplateStamp(t, env, "app")

	mounts := func() map[string]string {
		out := map[string]string{}
		for _, m := range getDeploy(t, env, "app").Spec.Template.Spec.Containers[0].VolumeMounts {
			out[m.MountPath] = m.Name
		}
		return out
	}

	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.Wiring.MountPath = "/etc/moved" })
	reconcileN(t, r, key, 1)
	if m := mounts(); m["/etc/moved"] == "" || m["/etc/kohen/config"] != "" {
		t.Errorf("mountPath change not applied: %v", m)
	}

	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.SecretRefs[0].NativeSecret.Name = "ca-secret" })
	reconcileN(t, r, key, 1)
	var names []string
	for _, v := range getDeploy(t, env, "app").Spec.Template.Spec.Volumes {
		if v.Secret != nil {
			names = append(names, v.Secret.SecretName)
		}
	}
	if len(names) != 1 || names[0] != "ca-secret" {
		t.Errorf("secret volumes = %v, want [ca-secret]", names)
	}

	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.SecretRefs = nil })
	reconcileN(t, r, key, 1)
	if m := mounts(); len(m) != 1 {
		t.Errorf("removed secretRef still mounted: %v", m)
	}
	if got := podTemplateStamp(t, env, "app"); got != stamp {
		t.Errorf("stamp moved from %q to %q without a content change", stamp, got)
	}
}

// TestStrippedWiringIsRestored: another client that drops the mount loses to the
// next reconcile, although the stamp still matches.
func TestStrippedWiringIsRestored(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "app")
	key := client.ObjectKeyFromObject(makeConfigSync(t, env, "sync", "app", kohenv1alpha1.RolloutAuto))
	r := newReconciler(env, &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"})
	reconcileN(t, r, key, 2)

	patch := client.RawPatch(types.JSONPatchType, []byte(`[
		{"op":"remove","path":"/spec/template/spec/containers/0/volumeMounts"},
		{"op":"remove","path":"/spec/template/spec/volumes"}]`))
	if err := env.Client.Patch(context.Background(), getDeploy(t, env, "app"), patch); err != nil {
		t.Fatal(err)
	}
	reconcileN(t, r, key, 1)
	spec := getDeploy(t, env, "app").Spec.Template.Spec
	if len(spec.Volumes) != 1 || len(spec.Containers[0].VolumeMounts) != 1 {
		t.Errorf("wiring not restored: %+v", spec)
	}
}

// TestWorkloadRefChangeReleasesOldTarget: the old workload keeps its config until
// the new one is wired, then loses every Kohen field.
func TestWorkloadRefChangeReleasesOldTarget(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "old")
	key := client.ObjectKeyFromObject(makeConfigSync(t, env, "sync", "old", kohenv1alpha1.RolloutAuto))
	r := newReconciler(env, &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"})
	reconcileN(t, r, key, 2)

	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.WorkloadRef.Name = "new" })
	reconcileN(t, r, key, 1)
	if len(getDeploy(t, env, "old").Spec.Template.Spec.Volumes) != 1 {
		t.Error("old workload was unwired before the new one exists")
	}

	makeDeployment(t, env, "new")
	reconcileN(t, r, key, 1)
	old := getDeploy(t, env, "old")
	if len(old.Spec.Template.Spec.Volumes) != 0 || podTemplateStamp(t, env, "old") != "" {
		t.Errorf("old workload still wired: %+v", old.Spec.Template)
	}
	if !configMapExists(t, env, "old-config") {
		t.Error("old ConfigMap pruned while the new rollout is in progress")
	}
	finishRollout(t, env, "new")
	reconcileN(t, r, key, 1)
	if !configMapExists(t, env, "old-config") {
		t.Error("old ConfigMap pruned while pods of the old workload still mount it")
	}
	finishRollout(t, env, "old")
	reconcileN(t, r, key, 1)
	if configMapExists(t, env, "old-config") || !configMapExists(t, env, "new-config") {
		t.Error("want only the new ConfigMap after the rollout")
	}
}

// TestWorkloadRefChangeLeavesTakenOverTargetAlone: a workload another ConfigSync
// has claimed meanwhile keeps that sync's wiring.
func TestWorkloadRefChangeLeavesTakenOverTargetAlone(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "shared")
	makeDeployment(t, env, "other")
	first := client.ObjectKeyFromObject(makeConfigSync(t, env, "a-first", "shared", kohenv1alpha1.RolloutAuto))
	r := newReconciler(env, &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"})
	reconcileN(t, r, first, 2)

	editSpec(t, env, first, func(s *kohenv1alpha1.ConfigSyncSpec) { s.WorkloadRef.Name = "other" })
	makeConfigSync(t, env, "b-second", "shared", kohenv1alpha1.RolloutAuto)
	reconcileN(t, r, first, 1)
	if len(getDeploy(t, env, "shared").Spec.Template.Spec.Volumes) != 1 {
		t.Error("unwired a workload that another ConfigSync targets")
	}
}

// TestSwitchToNoneDoesNotRestart: turning rollouts off must not itself roll.
func TestSwitchToNoneDoesNotRestart(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "app")
	key := client.ObjectKeyFromObject(makeConfigSync(t, env, "sync", "app", kohenv1alpha1.RolloutAuto))
	r := newReconciler(env, &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"})
	reconcileN(t, r, key, 2)
	template := getDeploy(t, env, "app").Spec.Template

	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.Rollout = kohenv1alpha1.RolloutNone })
	reconcileN(t, r, key, 2)
	d := getDeploy(t, env, "app")
	if !equality.Semantic.DeepEqual(d.Spec.Template, template) {
		t.Errorf("pod template changed by auto -> none: %+v", d.Spec.Template)
	}
	if d.Annotations[kohenv1alpha1.AnnotationConfigSHA] == "" {
		t.Error("object stamp missing in none mode")
	}

	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.Rollout = kohenv1alpha1.RolloutAuto })
	reconcileN(t, r, key, 1)
	d = getDeploy(t, env, "app")
	if got := d.Annotations[kohenv1alpha1.AnnotationConfigSHA]; got != "" {
		t.Errorf("object stamp %q left after none -> auto", got)
	}
	if !equality.Semantic.DeepEqual(d.Spec.Template, template) {
		t.Errorf("pod template changed by none -> auto: %+v", d.Spec.Template)
	}
}

// TestConfigMapRenamePrunesAfterRollout: pods of the previous version mount the
// old ConfigMap until they are replaced, so it must outlive the rollout.
func TestConfigMapRenamePrunesAfterRollout(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "app")
	key := client.ObjectKeyFromObject(makeConfigSync(t, env, "sync", "app", kohenv1alpha1.RolloutAuto))
	r := newReconciler(env, &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"})
	reconcileN(t, r, key, 2)

	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.ConfigMap.Name = "renamed" })
	reconcileN(t, r, key, 2)
	if !configMapExists(t, env, "app-config") || !configMapExists(t, env, "renamed") {
		t.Error("want both ConfigMaps during the rollout")
	}
	finishRollout(t, env, "app")
	reconcileN(t, r, key, 1)
	if configMapExists(t, env, "app-config") {
		t.Error("old ConfigMap not pruned after the rollout")
	}
}

// TestTakeover: a sync that leaves a workload to another one keeps the ConfigMap
// that the workload still mounts until the successor is ready to replace it.
func TestTakeover(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "shared")
	makeDeployment(t, env, "other")
	first := client.ObjectKeyFromObject(makeConfigSync(t, env, "a-first", "shared", kohenv1alpha1.RolloutAuto))
	f := &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"}
	r := newReconciler(env, f)
	reconcileN(t, r, first, 2)

	editSpec(t, env, first, func(s *kohenv1alpha1.ConfigSyncSpec) { s.WorkloadRef.Name = "other" })
	second := client.ObjectKeyFromObject(makeConfigSync(t, env, "b-second", "shared", kohenv1alpha1.RolloutAuto))
	reconcileN(t, r, first, 1)
	finishRollout(t, env, "other")
	finishRollout(t, env, "shared")
	reconcileN(t, r, first, 2)
	if !configMapExists(t, env, "shared-config") {
		t.Fatal("ConfigMap pruned although the workload mounts it and the successor has not synced")
	}

	// The successor wants the same ConfigMap name, so the first sync hands it over.
	reconcileN(t, r, second, 2)
	reconcileN(t, r, first, 1)
	reconcileN(t, r, second, 1)
	if !configMapExists(t, env, "shared-config") || condStatus(getCS(t, env, second), kohenv1alpha1.ConditionWorkloadWired) != metav1.ConditionTrue {
		t.Errorf("successor did not take over: %+v", getCS(t, env, second).Status)
	}
	if got := getCS(t, env, first).Status.WiredWorkloads; len(got) != 1 {
		t.Errorf("wiredWorkloads = %v", got)
	}
}

// TestDeletingOneOfTwoSyncsKeepsWiring: neither the incumbent nor the loser strips
// a workload that the other sync targets.
func TestDeletingOneOfTwoSyncsKeepsWiring(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "app")
	first := client.ObjectKeyFromObject(makeConfigSync(t, env, "a-first", "app", kohenv1alpha1.RolloutAuto))
	second := client.ObjectKeyFromObject(makeConfigSync(t, env, "b-second", "app", kohenv1alpha1.RolloutAuto))
	editSpec(t, env, second, func(s *kohenv1alpha1.ConfigSyncSpec) { s.ConfigMap.Name = "second-config" })
	r := newReconciler(env, &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"})
	reconcileN(t, r, first, 2)

	if err := env.Client.Delete(context.Background(), getCS(t, env, first)); err != nil {
		t.Fatal(err)
	}
	// The successor may well be reconciled before the finalizer of the first runs.
	reconcileN(t, r, second, 2)
	reconcileN(t, r, first, 1)
	vols := getDeploy(t, env, "app").Spec.Template.Spec.Volumes
	if len(vols) != 1 || vols[0].ConfigMap.Name != "second-config" {
		t.Errorf("volumes = %+v", vols)
	}
}

// TestLongErrorReachesStatus: an oversized message must not fail the status update.
func TestLongErrorReachesStatus(t *testing.T) {
	env := testenv.Start(t)
	makeDeployment(t, env, "app")
	key := client.ObjectKeyFromObject(makeConfigSync(t, env, "sync", "app", kohenv1alpha1.RolloutAuto))
	f := &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"}
	r := newReconciler(env, f)
	reconcileN(t, r, key, 2)
	f.err = errors.New(strings.Repeat("é", 40_000))
	reconcileN(t, r, key, 1)
	if got := condStatus(getCS(t, env, key), kohenv1alpha1.ConditionFetched); got != metav1.ConditionFalse {
		t.Errorf("Fetched = %q after a long error", got)
	}
}

// TestDaemonSetTarget: a DaemonSet is wired, stamped, tracked and released like
// the other kinds.
func TestDaemonSetTarget(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	labels := map[string]string{"app": "agent"}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "default"},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:1"}}},
			},
		},
	}
	if err := env.Client.Create(ctx, ds); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKeyFromObject(makeConfigSync(t, env, "sync", "agent", kohenv1alpha1.RolloutAuto))
	editSpec(t, env, key, func(s *kohenv1alpha1.ConfigSyncSpec) { s.WorkloadRef.Kind = "DaemonSet" })
	r := newReconciler(env, &fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"})
	get := func() *appsv1.DaemonSet {
		got := &appsv1.DaemonSet{}
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(ds), got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	reconcileN(t, r, key, 2)
	got := get()
	if len(got.Spec.Template.Spec.Volumes) != 1 || got.Spec.Template.Annotations[kohenv1alpha1.AnnotationConfigSHA] == "" {
		t.Fatalf("template = %+v", got.Spec.Template)
	}
	if cs := getCS(t, env, key); condStatus(cs, kohenv1alpha1.ConditionReady) == metav1.ConditionTrue {
		t.Error("Ready before the rollout finished")
	}
	got.Status = appsv1.DaemonSetStatus{
		ObservedGeneration: got.Generation, DesiredNumberScheduled: 1, CurrentNumberScheduled: 1,
		UpdatedNumberScheduled: 1, NumberReady: 1, NumberAvailable: 1,
	}
	if err := env.Client.Status().Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	reconcileN(t, r, key, 1)
	if cs := getCS(t, env, key); condStatus(cs, kohenv1alpha1.ConditionReady) != metav1.ConditionTrue {
		t.Errorf("status = %+v", cs.Status)
	}

	if err := env.Client.Delete(ctx, getCS(t, env, key)); err != nil {
		t.Fatal(err)
	}
	reconcileN(t, r, key, 1)
	if len(get().Spec.Template.Spec.Volumes) != 0 {
		t.Error("deletion left the DaemonSet wired")
	}
}
