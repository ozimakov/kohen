// Command gitserver is a tiny in-cluster smart-HTTP git server used only by the
// U1 end-to-end suite. It serves a seeded repository over HTTPS (self-signed,
// generated at startup) via git-http-backend, and exposes a small admin endpoint
// to commit config changes so the e2e can exercise rollout-on-change.
//
// It is NOT part of the operator and is never shipped; it lives under test/ and
// is built into a throwaway image loaded into kind.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func main() {
	addr := flag.String("addr", ":8443", "HTTPS listen address")
	root := flag.String("root", "/srv/git", "git project root")
	repo := flag.String("repo", "config", "repository name under root (served as <name>/.git)")
	flag.Parse()

	repoDir := filepath.Join(*root, *repo)
	if err := seedRepo(repoDir); err != nil {
		log.Fatalf("seeding repo: %v", err)
	}

	backend, err := gitHTTPBackend()
	if err != nil {
		log.Fatalf("locating git-http-backend: %v", err)
	}

	cgiHandler := &cgi.Handler{
		Path: backend,
		Root: "/",
		Dir:  *root,
		Env: []string{
			"GIT_PROJECT_ROOT=" + *root,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH=" + os.Getenv("PATH"),
		},
	}

	// Optional HTTP basic auth on the git (CGI) paths only, so the e2e can
	// exercise private-repo auth success/failure. /admin and /healthz stay open
	// (admin is only reached via an in-test port-forward).
	authUser := os.Getenv("AUTH_USER")
	authPass := os.Getenv("AUTH_PASS")

	mux := http.NewServeMux()
	// Admin: commit a config change. POST /admin/commit?path=app.yaml with the
	// new file content as the body; returns the new commit SHA.
	mux.HandleFunc("/admin/commit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		rel := r.URL.Query().Get("path")
		if rel == "" || strings.Contains(rel, "..") {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		sha, err := commitFile(repoDir, rel, body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, sha)
	})
	cert, err := selfSignedCert(os.Getenv("TLS_HOST"))
	if err != nil {
		log.Fatalf("generating cert: %v", err)
	}
	mux.HandleFunc("/admin/ca.crt", func(w http.ResponseWriter, _ *http.Request) {
		_ = pem.Encode(w, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	var gitHandler http.Handler = cgiHandler
	if authUser != "" || authPass != "" {
		gitHandler = requireBasicAuth(authUser, authPass, cgiHandler)
		log.Printf("basic auth required for git paths (user=%s)", authUser)
	}
	mux.Handle("/", gitHandler)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("gitserver serving %s over HTTPS on %s (repo path /%s/.git)", repoDir, *addr, *repo)
	log.Fatal(srv.ListenAndServeTLS("", ""))
}

// requireBasicAuth wraps next with HTTP basic auth using the given credentials.
func requireBasicAuth(user, pass string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || !subtleEqual(u, user) || !subtleEqual(p, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="kohen-e2e"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// subtleEqual compares two strings in constant time.
func subtleEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func gitHTTPBackend() (string, error) {
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		return "", err
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		return "", err
	}
	return backend, nil
}

func sig() *object.Signature {
	return &object.Signature{Name: "kohen-e2e", Email: "e2e@kohen.dev", When: time.Now()}
}

// seedRepo initializes repoDir with an initial commit on branch main if it does
// not already exist.
func seedRepo(repoDir string) error {
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err == nil {
		return nil // already seeded
	}
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		return err
	}
	r, err := gogit.PlainInit(repoDir, false)
	if err != nil {
		return err
	}
	if err := r.Storer.SetReference(
		plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName("main"))); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "svc"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(repoDir, "svc", "app.yaml"), []byte("greeting: hello-v1\n"), 0o644); err != nil {
		return err
	}
	wt, err := r.Worktree()
	if err != nil {
		return err
	}
	if err := wt.AddWithOptions(&gogit.AddOptions{All: true}); err != nil {
		return err
	}
	_, err = wt.Commit("seed", &gogit.CommitOptions{Author: sig()})
	return err
}

// commitFile writes rel with content and commits it, returning the new SHA.
func commitFile(repoDir, rel string, content []byte) (string, error) {
	r, err := gogit.PlainOpen(repoDir)
	if err != nil {
		return "", err
	}
	full := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		return "", err
	}
	wt, err := r.Worktree()
	if err != nil {
		return "", err
	}
	if err := wt.AddWithOptions(&gogit.AddOptions{All: true}); err != nil {
		return "", err
	}
	h, err := wt.Commit("update "+rel, &gogit.CommitOptions{Author: sig()})
	if err != nil {
		return "", err
	}
	return h.String(), nil
}

// selfSignedCert is valid for host, the name clients that verify TLS use.
func selfSignedCert(host string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	names := []string{"localhost", "gitserver"}
	if host != "" {
		names = append(names, host)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "kohen-e2e-gitserver"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              names,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, nil
}
