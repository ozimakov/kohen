//go:build e2e

package e2e

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
)

// TestU3GitOpsLive runs Kohen next to a real GitOps controller that continuously
// enforces the same Deployment (A10). KOHEN_GITOPS names the one installed:
// argocd or flux. The configuration is the one in the getting-started guide: no ignore rules.
func TestU3GitOpsLive(t *testing.T) {
	tool := os.Getenv("KOHEN_GITOPS")
	if tool == "" {
		t.Skip("set KOHEN_GITOPS to the installed GitOps controller (argocd or flux)")
	}
	ctx := context.Background()
	c := newClient(t)
	ns := "kohen-e2e-live-" + tool
	const port = 18490
	setupNamespace(t, c, ns)
	deployGitServer(t, c, ns, "gitserver", nil)
	ca := gitserverCA(t, ns, "gitserver", port)

	deployment := func(image string) string {
		return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: %s
spec:
  replicas: 1
  selector:
    matchLabels: {app: app}
  template:
    metadata:
      labels: {app: app}
    spec:
      containers:
        - name: app
          image: %s
`, ns, image)
	}
	const imageV1, imageV2 = "registry.k8s.io/pause:3.9", "registry.k8s.io/pause:3.10"
	commitFile(t, ns, "gitserver", port, "deploy/app.yaml", deployment(imageV1))

	var inSync func() error
	switch tool {
	case "argocd":
		inSync = argoApplication(t, c, ns)
	case "flux":
		inSync = fluxKustomization(t, c, ns, ca)
	default:
		t.Fatalf("unknown GitOps controller %q", tool)
	}
	waitDeployReady(t, c, ns, "app", 180*time.Second)

	// The private CA is trusted through ca.crt, with verification on.
	createCredentialSecret(t, c, ns, "git-ca", map[string][]byte{"ca.crt": ca})
	cs := newSecretSync("sync", ns, "svc", "app", kohenv1alpha1.RolloutAuto)
	cs.Spec.Source.AuthSecretRef = &kohenv1alpha1.LocalObjectReference{Name: "git-ca"}
	if err := c.Create(ctx, cs); err != nil {
		t.Fatalf("create configsync: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, cs) })
	key := client.ObjectKeyFromObject(cs)

	settled := func(what string) {
		t.Helper()
		configSyncReady(t, c, key, 120*time.Second)
		// Longer than several sync intervals of both controllers.
		waitStableGeneration(t, c, ns, "app", 35*time.Second, 120*time.Second)
		assertKohenWired(t, c, ns, "app")
		eventually(t, 60*time.Second, tool+" in sync after "+what, inSync)
	}
	settled("wiring")
	first := deployStamp(t, c, ns, "app")

	commitFile(t, ns, "gitserver", port, "svc/app.yaml", "greeting: v2\n")
	eventually(t, 90*time.Second, "config change rolled out", func() error {
		if deployStamp(t, c, ns, "app") == first {
			return fmt.Errorf("stamp unchanged")
		}
		return nil
	})
	settled("a config change")

	commitFile(t, ns, "gitserver", port, "deploy/app.yaml", deployment(imageV2))
	eventually(t, 180*time.Second, "new image deployed by "+tool, func() error {
		_ = inSync() // asks Argo CD to look at git again
		d := &appsv1.Deployment{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "app"}, d); err != nil {
			return err
		}
		if got := d.Spec.Template.Spec.Containers[0].Image; got != imageV2 {
			return fmt.Errorf("image = %s", got)
		}
		return nil
	})
	settled("a deployment change")
}

// gitserverCA returns the certificate that the in-cluster git server uses.
func gitserverCA(t *testing.T, ns, svc string, port int) []byte {
	t.Helper()
	pf := exec.Command("kubectl", "port-forward", "-n", ns, "svc/"+svc, fmt.Sprintf("%d:8443", port))
	if err := pf.Start(); err != nil {
		t.Fatalf("port-forward: %v", err)
	}
	defer func() { _ = pf.Process.Kill(); _ = pf.Wait() }()
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // fetching the test CA itself
	}}
	var ca []byte
	eventually(t, 30*time.Second, "gitserver CA", func() error {
		resp, err := hc.Get(fmt.Sprintf("https://127.0.0.1:%d/admin/ca.crt", port))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		ca, err = io.ReadAll(resp.Body)
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("status %s", resp.Status)
		}
		return err
	})
	return ca
}

// create creates an object of a kind this suite has no Go type for.
func create(t *testing.T, c client.Client, obj map[string]any) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{Object: obj}
	if err := c.Create(context.Background(), u); err != nil {
		t.Fatalf("create %s %s: %v", u.GetKind(), u.GetName(), err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), u) })
	return u
}

// argoApplication deploys deploy/ with automated sync and self-heal, and returns
// a check that Argo CD sees no difference. The check also triggers a refresh, as
// Argo CD polls git only every few minutes.
func argoApplication(t *testing.T, c client.Client, ns string) func() error {
	t.Helper()
	ctx := context.Background()
	repo := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-" + ns, Namespace: "argocd",
			Labels: map[string]string{"argocd.argoproj.io/secret-type": "repository"}},
		StringData: map[string]string{"type": "git", "url": gitURL(ns, "gitserver"), "insecure": "true"},
	}
	if err := c.Create(ctx, repo); err != nil {
		t.Fatalf("create argocd repository: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, repo) })
	app := create(t, c, map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": ns, "namespace": "argocd"},
		"spec": map[string]any{
			"project":     "default",
			"source":      map[string]any{"repoURL": gitURL(ns, "gitserver"), "targetRevision": "main", "path": "deploy"},
			"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": ns},
			"syncPolicy": map[string]any{
				"automated":   map[string]any{"prune": true, "selfHeal": true},
				"syncOptions": []any{"ServerSideApply=true"},
			},
		},
	})
	return func() error {
		got := app.DeepCopy()
		if err := c.Get(ctx, client.ObjectKeyFromObject(app), got); err != nil {
			return err
		}
		patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"annotations":{"argocd.argoproj.io/refresh":"normal"}}}`))
		if err := c.Patch(ctx, got.DeepCopy(), patch); err != nil {
			return err
		}
		status, _, _ := unstructured.NestedString(got.Object, "status", "sync", "status")
		if status != "Synced" {
			return fmt.Errorf("application is %q: %v", status, got.Object["status"])
		}
		return nil
	}
}

// fluxKustomization deploys deploy/ every 10 seconds, and returns a check that
// Flux is happy.
func fluxKustomization(t *testing.T, c client.Client, ns string, ca []byte) func() error {
	t.Helper()
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-ca", Namespace: ns},
		Data:       map[string][]byte{"ca.crt": ca},
	}); err != nil {
		t.Fatalf("create flux secret: %v", err)
	}
	create(t, c, map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1",
		"kind":       "GitRepository",
		"metadata":   map[string]any{"name": "app", "namespace": ns},
		"spec": map[string]any{
			"interval": "10s", "url": gitURL(ns, "gitserver"),
			"ref": map[string]any{"branch": "main"}, "secretRef": map[string]any{"name": "flux-ca"},
		},
	})
	ks := create(t, c, map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata":   map[string]any{"name": "app", "namespace": ns},
		"spec": map[string]any{
			"interval": "10s", "path": "./deploy", "prune": true, "force": false,
			"sourceRef": map[string]any{"kind": "GitRepository", "name": "app"},
		},
	})
	return func() error {
		got := ks.DeepCopy()
		if err := c.Get(ctx, client.ObjectKeyFromObject(ks), got); err != nil {
			return err
		}
		conds, _, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
		for _, x := range conds {
			if m, ok := x.(map[string]any); ok && m["type"] == "Ready" && m["status"] == "True" {
				return nil
			}
		}
		return fmt.Errorf("kustomization not ready: %v", conds)
	}
}
