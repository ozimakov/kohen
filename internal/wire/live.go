package wire

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
)

// Live is a workload as currently stored in the cluster.
type Live struct {
	obj *unstructured.Unstructured
}

// Get reads the workload. A missing workload is a ReasonWorkloadNotFound error.
func (w *Wirer) Get(ctx context.Context, kind, ns, name string) (*Live, error) {
	gvk, ok := gvkFor(kind)
	if !ok {
		return nil, &Error{Reason: ReasonWireFailed, Msg: "unsupported workload kind " + kind}
	}
	u := w.base(gvk, ns, name)
	if err := w.client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &Error{Reason: ReasonWorkloadNotFound, Msg: fmt.Sprintf("%s %q not found", kind, name)}
		}
		return nil, &Error{Reason: ReasonWireFailed, Msg: "reading workload", Err: err}
	}
	return &Live{obj: u}, nil
}

// Into converts the workload to its typed form.
func (l *Live) Into(typed any) error {
	return runtime.DefaultUnstructuredConverter.FromUnstructured(l.obj.Object, typed)
}

// TemplateStamp is the version stamp on the pod template (rollout: auto).
func (l *Live) TemplateStamp() string {
	v, _, _ := unstructured.NestedString(l.obj.Object, "spec", "template", "metadata", "annotations", kohenv1alpha1.AnnotationConfigSHA)
	return v
}

// ObjectStamp is the version stamp on the workload object (rollout: none).
func (l *Live) ObjectStamp() string {
	return l.obj.GetAnnotations()[kohenv1alpha1.AnnotationConfigSHA]
}

// InSync reports whether the workload already carries exactly the wiring in s:
// every desired field is present with the desired value, and Kohen owns nothing
// beyond them. It lets a steady-state reconcile skip the workload write (A3)
// while still noticing spec edits and fields another manager removed.
func (l *Live) InSync(s Spec) bool {
	container, err := l.container(s.Container)
	if err != nil {
		return false
	}
	owned, ok := l.ownedFields()
	if !ok {
		return false
	}

	podSpec := digMap(l.obj.Object, "spec", "template", "spec")
	volumes := byKey(podSpec["volumes"], "name")
	target := byKey(podSpec["containers"], "name")[container]
	mounts := byKey(target["volumeMounts"], "mountPath")
	envs := byKey(target["env"], "name")

	want := ownedSet{}
	want.add("volume", VolumeName)
	want.add("mount", container, s.MountPath)
	if digMap(volumes[VolumeName], "configMap")["name"] != s.ConfigMap ||
		mounts[s.MountPath]["name"] != VolumeName {
		return false
	}
	for _, f := range s.SecretFiles {
		vol := SecretVolumeName(f.RefName)
		want.add("volume", vol)
		want.add("mount", container, f.MountPath)
		if digMap(volumes[vol], "secret")["secretName"] != f.SecretName ||
			mounts[f.MountPath]["name"] != vol {
			return false
		}
	}
	for _, e := range s.SecretEnv {
		want.add("env", container, e.EnvVar)
		ref := digMap(envs[e.EnvVar], "valueFrom", "secretKeyRef")
		if ref["name"] != e.SecretName || ref["key"] != e.Key {
			return false
		}
	}
	if s.ConfigSHA != "" {
		want.add("stamp")
		if l.TemplateStamp() != s.ConfigSHA {
			return false
		}
	}
	return maps.Equal(owned, want)
}

// container applies the "first container" default (R-WIRE.3) and checks that a
// named container exists.
func (l *Live) container(requested string) (string, error) {
	containers, _, _ := unstructured.NestedSlice(l.obj.Object, "spec", "template", "spec", "containers")
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		name, _ := cm["name"].(string)
		if name != "" && (requested == "" || requested == name) {
			return name, nil
		}
	}
	if requested == "" {
		return "", &Error{Reason: ReasonContainerNotFound, Msg: "workload has no containers"}
	}
	return "", &Error{Reason: ReasonContainerNotFound,
		Msg: fmt.Sprintf("container %q not found in %s %q", requested, l.obj.GetKind(), l.obj.GetName())}
}

// ownedSet is the set of wiring fields a field manager owns.
type ownedSet map[string]struct{}

func (o ownedSet) add(parts ...string) { o[strings.Join(parts, "\x00")] = struct{}{} }

// ownedFields extracts the wiring entries Kohen's field manager owns from the
// object's managedFields. It reports false when Kohen has not applied yet.
func (l *Live) ownedFields() (ownedSet, bool) {
	for _, mf := range l.obj.GetManagedFields() {
		if mf.Manager != FieldManager || mf.Operation != metav1.ManagedFieldsOperationApply ||
			mf.Subresource != "" || mf.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal(mf.FieldsV1.GetRawBytes(), &fields); err != nil {
			return nil, false
		}
		owned := ownedSet{}
		tmpl := digMap(fields, "f:spec", "f:template")
		podSpec := digMap(tmpl, "f:spec")
		for _, name := range entryKeys(podSpec["f:volumes"], "name") {
			owned.add("volume", name)
		}
		containers, _ := podSpec["f:containers"].(map[string]any)
		for key, c := range containers {
			name, ok := entryKey(key, "name")
			if !ok {
				continue
			}
			cm, _ := c.(map[string]any)
			for _, path := range entryKeys(cm["f:volumeMounts"], "mountPath") {
				owned.add("mount", name, path)
			}
			for _, env := range entryKeys(cm["f:env"], "name") {
				owned.add("env", name, env)
			}
		}
		if _, ok := digMap(tmpl, "f:metadata", "f:annotations")["f:"+kohenv1alpha1.AnnotationConfigSHA]; ok {
			owned.add("stamp")
		}
		return owned, true
	}
	return nil, false
}

// entryKeys lists the values of key across a FieldsV1 associative list.
func entryKeys(list any, key string) []string {
	m, _ := list.(map[string]any)
	var out []string
	for k := range m {
		if v, ok := entryKey(k, key); ok {
			out = append(out, v)
		}
	}
	return out
}

// entryKey reads key from a FieldsV1 associative-list key such as
// `k:{"name":"kohen-config"}`.
func entryKey(raw, key string) (string, bool) {
	body, ok := strings.CutPrefix(raw, "k:")
	if !ok {
		return "", false
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(body), &fields); err != nil {
		return "", false
	}
	v, ok := fields[key].(string)
	return v, ok
}

// digMap follows nested maps, returning an empty map when a step is missing.
func digMap(m map[string]any, path ...string) map[string]any {
	for _, p := range path {
		m, _ = m[p].(map[string]any)
	}
	return m
}

// byKey indexes a list of maps by one of their string fields.
func byKey(list any, key string) map[string]map[string]any {
	out := map[string]map[string]any{}
	items, _ := list.([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		if v, ok := m[key].(string); ok {
			out[v] = m
		}
	}
	return out
}

// Wired reports whether the workload carries any field of Kohen's.
func (l *Live) Wired() bool {
	if l.ObjectStamp() != "" {
		return true
	}
	for _, mf := range l.obj.GetManagedFields() {
		if mf.Manager == FieldManager && mf.Operation == metav1.ManagedFieldsOperationApply && mf.Subresource == "" {
			return true
		}
	}
	return false
}
