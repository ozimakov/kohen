// Package testenv provides a reusable envtest bootstrap for Tier 2 integration
// tests (PLAN S0.2): a real API server + etcd with Kohen's CRDs installed.
//
// Tests that use it are skipped automatically when KUBEBUILDER_ASSETS is not
// set, so `go test ./...` still passes on machines without envtest binaries.
// CI sets KUBEBUILDER_ASSETS so these tests run there.
package testenv

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
)

// Env is a running test control plane.
type Env struct {
	Cfg    *rest.Config
	Client client.Client
}

// shared holds the control planes started by this test process, keyed by their
// CRD directories, so a package pays the (multi-second) boot cost once instead
// of once per test. It is only used by packages whose TestMain calls Main,
// which owns the teardown.
var shared struct {
	mu      sync.Mutex
	enabled bool
	envs    map[string]*sharedEnv
}

type sharedEnv struct {
	env  *Env
	stop func() error
}

// Main runs a package's tests against a control plane shared between them and
// stops it afterwards. Use it from TestMain:
//
//	func TestMain(m *testing.M) { testenv.Main(m) }
//
// Start resets the shared state after each test, so tests stay independent but
// MUST NOT call t.Parallel.
func Main(m *testing.M) {
	shared.mu.Lock()
	shared.enabled = true
	shared.envs = map[string]*sharedEnv{}
	shared.mu.Unlock()

	code := m.Run()

	shared.mu.Lock()
	defer shared.mu.Unlock()
	for _, e := range shared.envs {
		if err := e.stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stopping envtest: %v\n", err)
		}
	}
	os.Exit(code)
}

// Start returns a running envtest control plane with the Kohen CRDs installed
// and a client wired to the combined scheme. It registers cleanup on t and
// skips the test if KUBEBUILDER_ASSETS is unset. In packages using Main the
// control plane is shared and only its test objects are removed on cleanup;
// otherwise each call boots its own.
//
// extraCRDDirs are additional CRD directories (repo-relative) to install
// alongside Kohen's own — e.g. "test/crds" for the ExternalSecret CRD used by
// ESO integration tests.
func Start(t *testing.T, extraCRDDirs ...string) *Env {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; skipping envtest (Tier 2) test")
	}

	shared.mu.Lock()
	defer shared.mu.Unlock()
	if !shared.enabled {
		env, stop := boot(t, extraCRDDirs)
		t.Cleanup(func() {
			if err := stop(); err != nil {
				t.Logf("stopping envtest: %v", err)
			}
		})
		return env
	}

	key := strings.Join(extraCRDDirs, "|")
	e, ok := shared.envs[key]
	if !ok {
		env, stop := boot(t, extraCRDDirs)
		e = &sharedEnv{env: env, stop: stop}
		shared.envs[key] = e
	}
	t.Cleanup(func() { reset(t, e.env) })
	return e.env
}

func boot(t *testing.T, extraCRDDirs []string) (*Env, func() error) {
	t.Helper()
	root := repoRoot(t)
	crdPaths := []string{filepath.Join(root, "config", "crd", "bases")}
	for _, d := range extraCRDDirs {
		crdPaths = append(crdPaths, filepath.Join(root, filepath.FromSlash(d)))
	}
	e := &envtest.Environment{
		CRDDirectoryPaths:     crdPaths,
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := e.Start()
	if err != nil {
		t.Fatalf("starting envtest: %v", err)
	}

	if err := kohenv1alpha1.AddToScheme(scheme.Scheme); err != nil {
		_ = e.Stop()
		t.Fatalf("registering scheme: %v", err)
	}

	cl, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		_ = e.Stop()
		t.Fatalf("creating client: %v", err)
	}
	return &Env{Cfg: cfg, Client: cl}, e.Stop
}

// reset removes every object the tests create so the next test starts clean.
// Finalizers are cleared first: no controller runs in envtest to honor them.
func reset(t *testing.T, env *Env) {
	t.Helper()
	ctx := context.Background()
	lists := []client.ObjectList{
		&kohenv1alpha1.ConfigSyncList{},
		&appsv1.DeploymentList{},
		&appsv1.StatefulSetList{},
		&appsv1.DaemonSetList{},
		&corev1.ConfigMapList{},
		&corev1.SecretList{},
	}
	for _, v := range []string{"v1", "v1beta1"} {
		l := &unstructured.UnstructuredList{}
		l.SetGroupVersionKind(schema.GroupVersionKind{Group: "external-secrets.io", Version: v, Kind: "ExternalSecretList"})
		lists = append(lists, l)
	}
	sealed := &unstructured.UnstructuredList{}
	sealed.SetGroupVersionKind(schema.GroupVersionKind{Group: "bitnami.com", Version: "v1alpha1", Kind: "SealedSecretList"})
	lists = append(lists, sealed)
	for _, l := range lists {
		if err := env.Client.List(ctx, l, client.InNamespace("default")); err != nil {
			if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
				continue // optional CRD not installed in this environment
			}
			t.Fatalf("resetting envtest: listing %T: %v", l, err)
		}
		items, err := meta.ExtractList(l)
		if err != nil {
			t.Fatalf("resetting envtest: %v", err)
		}
		for _, it := range items {
			o := it.(client.Object)
			if len(o.GetFinalizers()) > 0 {
				patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))
				if err := env.Client.Patch(ctx, o, patch); client.IgnoreNotFound(err) != nil {
					t.Fatalf("resetting envtest: clearing finalizers: %v", err)
				}
			}
			if err := env.Client.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
				t.Fatalf("resetting envtest: deleting %s: %v", o.GetName(), err)
			}
		}
	}
}

// repoRoot walks up from the working directory to the module root (the directory
// containing go.mod).
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate go.mod (module root)")
		}
		dir = parent
	}
}
