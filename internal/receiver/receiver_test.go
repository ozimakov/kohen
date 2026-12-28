package receiver

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kohenv1alpha1 "github.com/ozimakov/kohen/api/v1alpha1"
)

const secret = "s3cret"

func sign(key, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestAuthentication(t *testing.T) {
	const body = `{"ref":"refs/heads/main","repository":{"clone_url":"https://github.com/acme/config.git"}}`
	for name, tc := range map[string]struct {
		header, value, body string
		want                int
	}{
		"github":            {"X-Hub-Signature-256", sign(secret, body), body, 202},
		"bitbucket":         {"X-Hub-Signature", sign(secret, body), body, 202},
		"gitlab":            {"X-Gitlab-Token", secret, body, 202},
		"no signature":      {"X-Other", "x", body, 401},
		"wrong secret":      {"X-Hub-Signature-256", sign("other", body), body, 401},
		"changed body":      {"X-Hub-Signature-256", sign(secret, body), body + " ", 401},
		"empty signature":   {"X-Hub-Signature-256", "sha256=", body, 401},
		"not hex":           {"X-Hub-Signature-256", "sha256=zz", body, 401},
		"sha1 signature":    {"X-Hub-Signature", "sha1=0123", body, 401},
		"wrong token":       {"X-Gitlab-Token", secret + "x", body, 401},
		"not json":          {"X-Gitlab-Token", secret, "payload=x", 400},
		"no repository":     {"X-Gitlab-Token", secret, `{"zen":"hi"}`, 400},
		"payload too large": {"X-Gitlab-Token", secret, strings.Repeat(" ", maxBody+1), 413},
	} {
		t.Run(name, func(t *testing.T) {
			h := (&Receiver{Secret: []byte(secret)}).handler()
			req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(tc.body))
			req.Header.Set(tc.header, tc.value)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestStartNeedsSecret(t *testing.T) {
	if err := (&Receiver{Address: "127.0.0.1:0"}).Start(context.Background()); err == nil {
		t.Error("started without a secret")
	}
}

func TestQueueFull(t *testing.T) {
	r := &Receiver{Secret: []byte(secret)}
	h := r.handler()
	code := 0
	for range queueLength + 1 {
		req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"project":{"git_http_url":"https://gitlab.com/a/b.git"}}`))
		req.Header.Set("X-Gitlab-Token", secret)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		code = rec.Code
	}
	if code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", code)
	}
}

func TestRequest(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := kohenv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sync := func(name, url, ref string, suspend bool) *kohenv1alpha1.ConfigSync {
		return &kohenv1alpha1.ConfigSync{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Spec:       kohenv1alpha1.ConfigSyncSpec{Source: kohenv1alpha1.GitSource{URL: url, Ref: ref}, Suspend: suspend},
		}
	}
	objects := []*kohenv1alpha1.ConfigSync{
		sync("https", "https://git.example.com/acme/config.git", "main", false),
		sync("default-ref", "https://user:pw@git.example.com/acme/config", "", false),
		sync("ssh", "ssh://git@git.example.com:2222/acme/config.git", "main", false),
		sync("scp", "git@git.example.com:acme/config.git", "main", false),
		sync("ssh-443", "ssh://git@ssh.git.example.com:443/acme/config.git", "main", false),
		sync("tag", "https://git.example.com/acme/config.git", "v1", false),
		sync("other-repo", "https://git.example.com/acme/config-2.git", "main", false),
		sync("other-host", "https://evil.example.com/acme/config.git", "main", false),
		sync("suspended", "https://git.example.com/acme/config.git", "main", true),
	}
	mainSyncs := "https default-ref ssh scp ssh-443"
	for name, tc := range map[string]struct{ body, want string }{
		"github": {`{"ref":"refs/heads/main","repository":{"full_name":"acme/config","html_url":"https://git.example.com/acme/config",
			"clone_url":"https://git.example.com/acme/config.git","ssh_url":"git@git.example.com:acme/config.git"}}`, mainSyncs},
		"gitlab": {`{"ref":"refs/heads/main","project":{"id":1,"git_ssh_url":"git@git.example.com:acme/config.git"}}`, mainSyncs},
		"bitbucket": {`{"push":{},"repository":{"links":{"html":{"href":"https://git.example.com/acme/config"}}}}`,
			mainSyncs + " tag"},
		"tag":          {`{"ref":"refs/tags/v1","repository":{"clone_url":"https://git.example.com/Acme/Config.git"}}`, "tag"},
		"other branch": {`{"ref":"refs/heads/dev","repository":{"clone_url":"https://git.example.com/acme/config.git"}}`, ""},
		"unknown repo": {`{"ref":"refs/heads/main","repository":{"clone_url":"https://git.example.com/x/y.git"}}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := fake.NewClientBuilder().WithScheme(scheme)
			for _, o := range objects {
				b = b.WithObjects(o.DeepCopy())
			}
			r := &Receiver{Client: b.Build()}
			p, ok := parse([]byte(tc.body))
			if !ok {
				t.Fatal("payload not understood")
			}
			if _, err := r.request(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			var list kohenv1alpha1.ConfigSyncList
			if err := r.Client.List(context.Background(), &list); err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{}
			for _, n := range strings.Fields(tc.want) {
				want[n] = true
			}
			for _, cs := range list.Items {
				if _, got := cs.Annotations[kohenv1alpha1.AnnotationSyncNow]; got != want[cs.Name] {
					t.Errorf("%s: sync requested = %v, want %v", cs.Name, got, want[cs.Name])
				}
			}
		})
	}
}

// Unauthenticated callers cannot make Kohen hold large headers.
func TestConnectionLimits(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	_ = probe.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- (&Receiver{Address: address, Secret: []byte(secret)}).Start(ctx) }()

	var big net.Conn
	for range 50 {
		if big, err = net.Dial("tcp", address); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = big.Close() }()
	_, _ = big.Write([]byte("POST /hook HTTP/1.1\r\nHost: x\r\nX-Fill: " + strings.Repeat("a", 32<<10) + "\r\n\r\n"))
	_ = big.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, _ := bufio.NewReader(big).ReadString('\n')
	if !strings.Contains(line, "431") {
		t.Errorf("oversized headers: got %q, want status 431", line)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start = %v", err)
	}
}
