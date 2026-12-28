package controller

import (
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
	"github.com/ozimakov/kohen/internal/apply"
)

const (
	// A failing sync is retried after 1s, 2s, 4s, … up to every 5 minutes: soon
	// enough to recover from a blip, rare enough not to hammer a git host.
	minRetryDelay = time.Second
	maxRetryDelay = 5 * time.Minute
)

func retryLimiter() workqueue.TypedRateLimiter[reconcile.Request] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](minRetryDelay, maxRetryDelay)
}

// ConfigureManager sets the cache and client options the controller relies on.
// watchNamespace restricts the operator to one namespace, so that it needs only
// namespaced RBAC (SPEC §16); empty means all namespaces.
//
// ConfigMaps and workloads are watched as metadata and read live. Caching them
// whole would hold every such object in the cluster in memory, and only Kohen's
// own ConfigMaps are watched at all (SPEC T6). Of Secrets, only labeled git
// credentials are cached, which also bounds what a compromised operator holds
// (TM8).
func ConfigureManager(opts *ctrl.Options, watchNamespace string) {
	opts.Cache = cache.Options{
		DefaultTransform: cache.TransformStripManagedFields(),
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {
				Label: labels.SelectorFromSet(labels.Set{kohenv1alpha1.LabelGitCredential: "true"}),
			},
			&corev1.ConfigMap{}: {
				Label: labels.SelectorFromSet(labels.Set{apply.ManagedByLabel: apply.ManagedByValue}),
			},
		},
	}
	if watchNamespace != "" {
		opts.Cache.DefaultNamespaces = map[string]cache.Config{watchNamespace: {}}
	}
	opts.Client.Cache = &client.CacheOptions{
		DisableFor: []client.Object{&corev1.ConfigMap{}, &appsv1.Deployment{}, &appsv1.StatefulSet{}, &appsv1.DaemonSet{}},
	}
}
