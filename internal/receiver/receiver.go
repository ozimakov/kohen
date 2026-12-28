// Package receiver accepts push webhooks from git hosts and asks the affected
// ConfigSyncs to sync right away (SPEC R6.1). It is optional: a lost webhook
// only means waiting for the next poll.
//
// A webhook cannot make Kohen read anything new. The payload is used only to
// choose which existing ConfigSyncs to sync, never as a source of config.
package receiver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/netutil"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
	"github.com/ozimakov/kohen/internal/git"
	"github.com/ozimakov/kohen/internal/metrics"
)

const (
	// Path is where webhooks are accepted.
	Path = "/hook"

	// maxBody bounds what an unauthenticated caller can make Kohen hold. A push
	// with a longer payload is left to polling.
	maxBody        = 2 << 20
	maxConcurrent  = 16
	maxConnections = 64
	readTimeout    = 10 * time.Second
	queueLength    = 100
)

// Receiver is an HTTP server and a manager.Runnable.
type Receiver struct {
	// Client lists ConfigSyncs and marks them for syncing.
	Client client.Client
	// Address to listen on, e.g. ":9292".
	Address string
	// Secret is shared with the git host. It must not be empty.
	Secret []byte

	slots chan struct{}
	queue chan push
}

// push is what Kohen takes from a webhook.
type push struct {
	repos map[string]bool // git.RepoKey of every URL the payload has for the repository
	ref   string          // branch or tag; empty if the host does not say
}

// NeedLeaderElection implements manager.LeaderElectionRunnable. A webhook can
// reach any replica; the annotation it sets reaches the leader.
func (r *Receiver) NeedLeaderElection() bool { return false }

// Start implements manager.Runnable.
func (r *Receiver) Start(ctx context.Context) error {
	if len(r.Secret) == 0 {
		return errors.New("the webhook receiver needs a secret")
	}
	listener, err := net.Listen("tcp", r.Address)
	if err != nil {
		return err
	}
	// Idle or slow connections would otherwise add up until the operator runs out
	// of memory, which would stop all syncs.
	listener = netutil.LimitListener(listener, maxConnections)
	srv := &http.Server{
		Handler:           r.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       readTimeout,
		WriteTimeout:      2 * readTimeout,
		IdleTimeout:       readTimeout,
		MaxHeaderBytes:    8 << 10,
	}
	go r.work(ctx)
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	logf.FromContext(ctx).WithName("receiver").Info("accepting webhooks", "address", r.Address, "path", Path)
	if err := srv.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (r *Receiver) handler() http.Handler {
	r.slots = make(chan struct{}, maxConcurrent)
	r.queue = make(chan push, queueLength)
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+Path, func(w http.ResponseWriter, req *http.Request) {
		result, status := r.receive(w, req)
		metrics.WebhooksTotal.WithLabelValues(result).Inc()
		w.WriteHeader(status)
	})
	return mux
}

func (r *Receiver) receive(w http.ResponseWriter, req *http.Request) (result string, status int) {
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		return "busy", http.StatusServiceUnavailable
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return "invalid", http.StatusRequestEntityTooLarge
		}
		return "invalid", http.StatusBadRequest
	}
	if !r.authentic(req.Header, body) {
		return "unauthorized", http.StatusUnauthorized
	}
	p, ok := parse(body)
	if !ok {
		return "invalid", http.StatusBadRequest
	}
	select {
	case r.queue <- p:
		return "accepted", http.StatusAccepted
	default:
		return "busy", http.StatusServiceUnavailable
	}
}

// authentic checks the HMAC-SHA256 signature that GitHub, Gitea, Forgejo and
// Bitbucket send, or the plain token that GitLab sends.
func (r *Receiver) authentic(h http.Header, body []byte) bool {
	for _, name := range []string{"X-Hub-Signature-256", "X-Hub-Signature"} {
		if hexSum, ok := strings.CutPrefix(h.Get(name), "sha256="); ok {
			got, err := hex.DecodeString(hexSum)
			if err != nil {
				return false
			}
			mac := hmac.New(sha256.New, r.Secret)
			mac.Write(body)
			return hmac.Equal(got, mac.Sum(nil))
		}
	}
	if token := h.Get("X-Gitlab-Token"); token != "" {
		return subtle.ConstantTimeCompare([]byte(token), r.Secret) == 1
	}
	return false
}

// parse finds the repository's URLs and the pushed ref. Git hosts name the
// fields differently, so every URL in the "repository" and "project" objects
// counts. One that is not a clone URL matches no ConfigSync.
func parse(body []byte) (push, bool) {
	var payload struct {
		Ref        string `json:"ref"`
		Repository any    `json:"repository"`
		Project    any    `json:"project"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return push{}, false
	}
	p := push{repos: map[string]bool{}, ref: shortRef(payload.Ref)}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			if key := git.RepoKey(v); key != "" {
				p.repos[key] = true
			}
		case map[string]any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(payload.Repository)
	walk(payload.Project)
	return p, len(p.repos) > 0
}

func shortRef(ref string) string {
	return strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
}

func (p push) concerns(cs *kohenv1alpha1.ConfigSync) bool {
	if cs.Spec.Suspend || !cs.DeletionTimestamp.IsZero() || !p.repos[git.RepoKey(cs.Spec.Source.URL)] {
		return false
	}
	ref := cs.Spec.Source.Ref
	if ref == "" {
		ref = git.DefaultRef
	}
	return p.ref == "" || p.ref == shortRef(ref)
}

// work marks ConfigSyncs outside the request: git hosts give up on a webhook
// after some seconds, and one repository can feed many ConfigSyncs.
func (r *Receiver) work(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-r.queue:
			if n, err := r.request(ctx, p); err != nil {
				logf.FromContext(ctx).WithName("receiver").Error(err, "requesting a sync; polling will catch up", "requested", n)
			}
		}
	}
}

func (r *Receiver) request(ctx context.Context, p push) (int, error) {
	var list kohenv1alpha1.ConfigSyncList
	if err := r.Client.List(ctx, &list); err != nil {
		return 0, err
	}
	var errs []error
	requested := 0
	for i := range list.Items {
		cs := &list.Items[i]
		if !p.concerns(cs) {
			continue
		}
		base := cs.DeepCopy()
		if cs.Annotations == nil {
			cs.Annotations = map[string]string{}
		}
		cs.Annotations[kohenv1alpha1.AnnotationSyncNow] = time.Now().UTC().Format(time.RFC3339Nano)
		if err := r.Client.Patch(ctx, cs, client.MergeFrom(base)); err != nil {
			errs = append(errs, client.IgnoreNotFound(err))
			continue
		}
		requested++
	}
	return requested, errors.Join(errs...)
}
