package rollout_test

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
	"github.com/ozimakov/kohen/internal/rollout"
)

func ptr[T any](v T) *T { return &v }

func TestVersion(t *testing.T) {
	const full = "0123456789abcdef0123456789abcdef01234567"
	if got := rollout.Version(full, "cafe", nil); got != "git:0123456789ab-cfg:cafe" {
		t.Fatalf("Version = %q", got)
	}
	if got := rollout.Version("abc", "cafe", nil); got != "git:abc-cfg:cafe" {
		t.Fatalf("Version(short commit) = %q", got)
	}

	a := rollout.Version(full, "cafe", []string{"a=1", "b=2"})
	if !strings.HasPrefix(a, "git:0123456789ab-cfg:cafe-sec:") {
		t.Fatalf("Version(with secrets) = %q", a)
	}
	if b := rollout.Version(full, "cafe", []string{"b=2", "a=1"}); a != b {
		t.Errorf("version depends on token order: %q vs %q", a, b)
	}
	if b := rollout.Version(full, "cafe", []string{"a=1", "b=3"}); a == b {
		t.Errorf("version unchanged after a token changed: %q", a)
	}
}

func TestContentHash(t *testing.T) {
	base := rollout.ContentHash(map[string]string{"a": "1", "b": "2"}, nil)
	if got := rollout.ContentHash(map[string]string{"b": "2", "a": "1"}, nil); got != base {
		t.Errorf("hash is not deterministic: %q vs %q", got, base)
	}
	for name, other := range map[string]string{
		"value changed":    rollout.ContentHash(map[string]string{"a": "1", "b": "3"}, nil),
		"key removed":      rollout.ContentHash(map[string]string{"a": "1"}, nil),
		"boundary shifted": rollout.ContentHash(map[string]string{"a": "1b", "": "2"}, nil),
		"text vs binary":   rollout.ContentHash(map[string]string{"a": "1"}, map[string][]byte{"b": []byte("2")}),
	} {
		if other == base {
			t.Errorf("%s: hash did not change", name)
		}
	}
}

func TestEffective(t *testing.T) {
	for name, tc := range map[string]struct{ stamp, desired, want string }{
		"never stamped":                {"", "git:a-cfg:1", "git:a-cfg:1"},
		"unrelated commit":             {"git:a-cfg:1", "git:b-cfg:1", "git:a-cfg:1"},
		"content changed":              {"git:a-cfg:1", "git:b-cfg:2", "git:b-cfg:2"},
		"path changed, same commit":    {"git:a-cfg:1", "git:a-cfg:2", "git:a-cfg:2"},
		"secret rotated":               {"git:a-cfg:1-sec:x", "git:a-cfg:1-sec:y", "git:a-cfg:1-sec:y"},
		"secret added":                 {"git:a-cfg:1", "git:a-cfg:1-sec:y", "git:a-cfg:1-sec:y"},
		"unrelated commit with secret": {"git:a-cfg:1-sec:x", "git:b-cfg:1-sec:x", "git:a-cfg:1-sec:x"},
		"legacy stamp, same commit":    {"git:a", "git:a-cfg:1", "git:a"},
		"legacy stamp, new commit":     {"git:a", "git:b-cfg:1", "git:b-cfg:1"},
		"foreign stamp":                {"whatever", "git:a-cfg:1", "git:a-cfg:1"},
	} {
		if got := rollout.Effective(tc.stamp, tc.desired); got != tc.want {
			t.Errorf("%s: Effective(%q, %q) = %q, want %q", name, tc.stamp, tc.desired, got, tc.want)
		}
	}
}

func TestStatefulSetSupported(t *testing.T) {
	ok := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{
		UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}}}
	if s, _ := rollout.StatefulSetSupported(ok); !s {
		t.Errorf("RollingUpdate should be supported")
	}
	bad := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{
		UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}}}
	if s, msg := rollout.StatefulSetSupported(bad); s || msg == "" {
		t.Errorf("OnDelete should be unsupported")
	}
}

func TestDeploymentSupported(t *testing.T) {
	rolling := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{
		Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType}}}
	if s, _ := rollout.DeploymentSupported(rolling); !s {
		t.Errorf("RollingUpdate should be supported")
	}
	// Empty strategy type defaults to RollingUpdate on the API server.
	if s, _ := rollout.DeploymentSupported(&appsv1.Deployment{}); !s {
		t.Errorf("default (empty) strategy should be supported")
	}
	recreate := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{
		Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}}}
	if s, msg := rollout.DeploymentSupported(recreate); s || msg == "" {
		t.Errorf("Recreate should be unsupported")
	}
}

func TestDeploymentProgress(t *testing.T) {
	tests := []struct {
		name         string
		d            *appsv1.Deployment
		wantComplete bool
		wantReason   string
	}{
		{
			name: "complete",
			d: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr[int32](2)},
				Status: appsv1.DeploymentStatus{
					ObservedGeneration: 3, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2,
				},
			},
			wantComplete: true, wantReason: kohenv1alpha1.ReasonSynced,
		},
		{
			name: "generation not observed",
			d: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 4},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr[int32](2)},
				Status:     appsv1.DeploymentStatus{ObservedGeneration: 3},
			},
			wantComplete: false, wantReason: kohenv1alpha1.ReasonRollingOut,
		},
		{
			name: "updating",
			d: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr[int32](3)},
				Status: appsv1.DeploymentStatus{
					ObservedGeneration: 3, Replicas: 3, UpdatedReplicas: 1, AvailableReplicas: 1,
				},
			},
			wantComplete: false, wantReason: kohenv1alpha1.ReasonRollingOut,
		},
		{
			name: "old replicas pending",
			d: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr[int32](2)},
				Status: appsv1.DeploymentStatus{
					ObservedGeneration: 3, Replicas: 3, UpdatedReplicas: 2, AvailableReplicas: 2,
				},
			},
			wantComplete: false, wantReason: kohenv1alpha1.ReasonRollingOut,
		},
		{
			name: "progress deadline exceeded",
			d: &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr[int32](2)},
				Status: appsv1.DeploymentStatus{
					ObservedGeneration: 3,
					Conditions: []appsv1.DeploymentCondition{{
						Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
						Reason: "ProgressDeadlineExceeded", Message: "deadline",
					}},
				},
			},
			wantComplete: false, wantReason: kohenv1alpha1.ReasonProgressDeadlineExceeded,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := rollout.DeploymentProgress(tc.d)
			if p.Complete != tc.wantComplete || p.Reason != tc.wantReason {
				t.Fatalf("got {%v %q}, want {%v %q}", p.Complete, p.Reason, tc.wantComplete, tc.wantReason)
			}
		})
	}
}

func TestStatefulSetProgress(t *testing.T) {
	complete := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr[int32](2)},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2, UpdatedReplicas: 2, ReadyReplicas: 2,
			CurrentRevision: "r2", UpdateRevision: "r2",
		},
	}
	if p := rollout.StatefulSetProgress(complete); !p.Complete {
		t.Errorf("expected complete, got %+v", p)
	}
	partitioned := complete.DeepCopy()
	partitioned.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr[int32](1)}
	partitioned.Status.UpdatedReplicas, partitioned.Status.CurrentRevision = 1, "r1"
	if p := rollout.StatefulSetProgress(partitioned); !p.Complete || !p.Partial {
		t.Errorf("expected a complete partitioned rollout, got %+v", p)
	}
	partitioned.Status.UpdatedReplicas = 0
	if p := rollout.StatefulSetProgress(partitioned); p.Complete {
		t.Errorf("expected rolling out, got %+v", p)
	}
	mid := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr[int32](2)},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 2, UpdatedReplicas: 1, ReadyReplicas: 1,
			CurrentRevision: "r1", UpdateRevision: "r2",
		},
	}
	if p := rollout.StatefulSetProgress(mid); p.Complete || p.Reason != kohenv1alpha1.ReasonRollingOut {
		t.Errorf("expected rolling out, got %+v", p)
	}
}

func TestDaemonSet(t *testing.T) {
	d := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration: 2, DesiredNumberScheduled: 3, UpdatedNumberScheduled: 3, NumberAvailable: 3,
		},
	}
	if ok, _ := rollout.DaemonSetSupported(d); !ok {
		t.Error("the default strategy should be supported")
	}
	if p := rollout.DaemonSetProgress(d); !p.Complete {
		t.Errorf("expected complete, got %+v", p)
	}
	for name, edit := range map[string]func(*appsv1.DaemonSet){
		"not observed":  func(d *appsv1.DaemonSet) { d.Status.ObservedGeneration = 1 },
		"not updated":   func(d *appsv1.DaemonSet) { d.Status.UpdatedNumberScheduled = 2 },
		"not available": func(d *appsv1.DaemonSet) { d.Status.NumberAvailable = 2 },
	} {
		mid := d.DeepCopy()
		edit(mid)
		if p := rollout.DaemonSetProgress(mid); p.Complete || p.Reason != kohenv1alpha1.ReasonRollingOut {
			t.Errorf("%s: expected rolling out, got %+v", name, p)
		}
	}
	d.Spec.UpdateStrategy.Type = appsv1.OnDeleteDaemonSetStrategyType
	if ok, msg := rollout.DaemonSetSupported(d); ok || msg == "" {
		t.Error("OnDelete should be unsupported")
	}
}
