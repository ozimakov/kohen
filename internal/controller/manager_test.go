package controller_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
	"github.com/ozimakov/kohen/internal/config"
	"github.com/ozimakov/kohen/internal/controller"
	"github.com/ozimakov/kohen/internal/git"
	"github.com/ozimakov/kohen/internal/testenv"
)

// stallingFetcher never answers for one URL, like a git server that hangs.
type stallingFetcher struct {
	fakeFetcher
	stallURL string
	stalled  chan struct{}
}

func (f *stallingFetcher) Fetch(ctx context.Context, ref git.Reference, cred *git.Credential) (*git.Result, error) {
	if ref.URL == f.stallURL {
		f.stalled <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.fakeFetcher.Fetch(ctx, ref, cred)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting: %s", what)
}

// TestManager runs the controller as the operator does: real watches, the
// production cache configuration, several workers.
func TestManager(t *testing.T) {
	env := testenv.Start(t)
	ctx, cancel := context.WithCancel(context.Background())

	opts := ctrl.Options{Scheme: scheme.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}}
	controller.ConfigureManager(&opts, "")
	mgr, err := ctrl.NewManager(env.Cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	f := &stallingFetcher{
		fakeFetcher: fakeFetcher{dir: fixtureDir(t, map[string]string{"app.yaml": "a: 1\n"}), commit: "aaaaaaaaaaaa1111"},
		stallURL:    "https://git.stalled.example/acme/config.git",
		stalled:     make(chan struct{}, 100),
	}
	if err := (&controller.ConfigSyncReconciler{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Recorder: record.NewFakeRecorder(1000), Fetcher: f,
	}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	}()

	// More syncs on a hanging server than there are workers, for the whole test.
	for i := range 2 * config.DefaultMaxConcurrentReconciles {
		name := fmt.Sprintf("stalled-%d", i)
		stalled := &kohenv1alpha1.ConfigSync{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: kohenv1alpha1.ConfigSyncSpec{
				Source: kohenv1alpha1.GitSource{URL: f.stallURL}, Path: "svc",
				WorkloadRef: kohenv1alpha1.WorkloadReference{Kind: "Deployment", Name: name},
			},
		}
		if err := env.Client.Create(ctx, stalled); err != nil {
			t.Fatal(err)
		}
	}
	for range config.DefaultMaxConcurrentReconciles / 2 {
		<-f.stalled
	}

	makeDeployment(t, env, "app")
	key := client.ObjectKeyFromObject(makeConfigSync(t, env, "sync", "app", kohenv1alpha1.RolloutAuto))
	eventually(t, "sync wired while another git server hangs", func() bool {
		return condStatus(getCS(t, env, key), kohenv1alpha1.ConditionWorkloadWired) == metav1.ConditionTrue
	})

	// A workload status change is noticed without waiting for the poll interval.
	finishRollout(t, env, "app")
	eventually(t, "Ready", func() bool {
		return condStatus(getCS(t, env, key), kohenv1alpha1.ConditionReady) == metav1.ConditionTrue
	})

	// So is the loss of the owned ConfigMap.
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "app-config", Namespace: "default"}}
	if err := env.Client.Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ConfigMap restored", func() bool { return configMapExists(t, env, "app-config") })

	// Only Kohen's ConfigMaps are watched, yet foreign ones are still seen and
	// never adopted.
	makeDeployment(t, env, "taken")
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "taken-config", Namespace: "default"}, Data: map[string]string{"mine": "1"}}
	if err := env.Client.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	taken := client.ObjectKeyFromObject(makeConfigSync(t, env, "taken", "taken", kohenv1alpha1.RolloutAuto))
	eventually(t, "adoption refused", func() bool {
		return conditionReasonOf(getCS(t, env, taken), kohenv1alpha1.ConditionReady) == kohenv1alpha1.ReasonDegraded
	})
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(foreign), foreign); err != nil || foreign.Data["mine"] != "1" || len(foreign.Data) != 1 {
		t.Errorf("foreign ConfigMap changed: %v, %v", foreign.Data, err)
	}
}
