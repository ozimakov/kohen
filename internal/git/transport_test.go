package git

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// mapResolver maps hostnames to fixed IPs for hermetic SSRF tests.
type mapResolver map[string][]net.IPAddr

func (f mapResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if addrs, ok := f[host]; ok {
		return addrs, nil
	}
	return nil, &net.DNSError{Err: "not found", Name: host}
}

func ipAddrs(ips ...string) []net.IPAddr {
	out := make([]net.IPAddr, 0, len(ips))
	for _, s := range ips {
		out = append(out, net.IPAddr{IP: net.ParseIP(s)})
	}
	return out
}

func TestGuardRedirect(t *testing.T) {
	res := mapResolver{
		"evil.example.com": ipAddrs("169.254.169.254"),
		"ok.example.com":   ipAddrs("93.184.216.34"),
	}
	tests := []struct {
		name      string
		allowList []string
		target    string
		wantErr   bool
	}{
		{name: "public host", target: "https://ok.example.com/x/info/refs?service=git-upload-pack"},
		{name: "metadata IP literal", target: "https://169.254.169.254/", wantErr: true},
		{name: "loopback literal", target: "https://127.0.0.1/", wantErr: true},
		{name: "metadata via DNS", target: "https://evil.example.com/", wantErr: true},
		{name: "downgrade to http", target: "http://ok.example.com/", wantErr: true},
		{name: "downgrade to file", target: "file://ok.example.com/", wantErr: true},
		{name: "on the allow-list", allowList: []string{"https://ok.example.com/team/repo"},
			target: "https://ok.example.com/team/repo/info/refs?service=git-upload-pack"},
		{name: "off the allow-list", allowList: []string{"github.com"},
			target: "https://ok.example.com/team/repo/info/refs", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.target)
			if err != nil {
				t.Fatal(err)
			}
			err = NewClient(Options{Resolver: res, AllowList: tc.allowList}).guardRedirect(context.Background(), u)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestDialBlocksRebinding: the early check sees a public address, the actual
// connection would go to loopback.
func TestDialBlocksRebinding(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		if conn, err := l.Accept(); err == nil {
			t.Error("connected to a blocked address")
			_ = conn.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())

	c := NewClient(Options{Resolver: mapResolver{"localhost": ipAddrs("93.184.216.34")}})
	cred := &Credential{PrivateKey: testRSAKeyPEM(t), InsecureIgnoreHostKey: true, InsecureSkipTLSVerify: true}
	for _, raw := range []string{"https://localhost:" + port + "/x.git", "ssh://git@localhost:" + port + "/x.git"} {
		_, err := c.Fetch(context.Background(), Reference{URL: raw}, cred)
		if r, _ := ReasonOf(err); r != ReasonSourceNotAllowed {
			t.Errorf("%s: reason = %v, want SourceNotAllowed (err %v)", raw, r, err)
		}
	}
}

func TestDialerExemptsProxy(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	addr := l.Addr().String()
	conn, err := guardedDialer{isProxy: func(a string) bool { return a == addr }}.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("egress proxy on loopback blocked: %v", err)
	}
	_ = conn.Close()
}

// TestHTTPRedirectHonorsAllowList fetches through a redirect to another origin.
func TestHTTPRedirectHonorsAllowList(t *testing.T) {
	srv := newHTTPGitServer(t, "", "")
	origin := strings.TrimSuffix(srv.url, "/repo.git")
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, origin+r.URL.RequestURI(), http.StatusMovedPermanently)
	}))
	defer front.Close()
	ref := Reference{URL: front.URL + "/repo.git", Ref: "main"}

	res, err := httpClient(front.URL, origin).Fetch(context.Background(), ref, insecureCred("", ""))
	if err != nil {
		t.Fatalf("redirect within the allow-list: %v", err)
	}
	_ = res.Cleanup()

	_, err = httpClient(front.URL).Fetch(context.Background(), ref, insecureCred("", ""))
	if r, _ := ReasonOf(err); r != ReasonSourceNotAllowed {
		t.Fatalf("reason = %v, want SourceNotAllowed (err %v)", r, err)
	}
}

// TestFetchTimeout: a server that accepts and then says nothing must not hold a
// worker forever, on either transport.
func TestFetchTimeout(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	_, port, _ := net.SplitHostPort(l.Addr().String())

	c := NewClient(Options{AllowLoopback: true, Timeout: 300 * time.Millisecond})
	cred := &Credential{PrivateKey: testRSAKeyPEM(t), InsecureIgnoreHostKey: true, InsecureSkipTLSVerify: true}
	for _, raw := range []string{"https://127.0.0.1:" + port + "/x.git", "ssh://git@127.0.0.1:" + port + "/x.git"} {
		start := time.Now()
		_, err := c.Fetch(context.Background(), Reference{URL: raw}, cred)
		if r, _ := ReasonOf(err); r != ReasonFetchFailed || !strings.Contains(err.Error(), "did not finish within") {
			t.Errorf("%s: err = %v, want a FetchFailed timeout", raw, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %s", raw, d)
		}
	}
}

func TestRemoveStaleCheckouts(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	stale, other := filepath.Join(tmp, checkoutPrefix+"123"), filepath.Join(tmp, "other")
	for _, d := range []string{stale, other} {
		if err := os.MkdirAll(filepath.Join(d, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveStaleCheckouts(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale checkout kept: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("unrelated directory removed: %v", err)
	}
}

// TestErrorsHideResponseBody: go-git appends the body of 401, 403 and 404 replies,
// which would show what any reachable HTTPS service answers.
func TestErrorsHideResponseBody(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, strings.Repeat("internal-data ", 4000), code)
		}))
		_, err := httpClient().Fetch(context.Background(), Reference{URL: srv.URL + "/x.git"}, insecureCred("", ""))
		srv.Close()
		want := ReasonFetchFailed
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			want = ReasonAuthFailed
		}
		if r, _ := ReasonOf(err); r != want || strings.Contains(err.Error(), "internal-data") {
			t.Errorf("%d: reason %v, error %.200q", code, r, err)
		}
	}
}

// TestURLSecrets: credentials in any form of source URL are found for redaction
// and removed from messages.
func TestURLSecrets(t *testing.T) {
	for _, raw := range []string{
		"https://hunter2x@git.example/x.git",
		"https://user:hunter2x@git.example/x.git",
		"ssh://git:hunter2x@git.example/x.git",
		"git:hunter2x@git.example:x.git",
	} {
		if !slices.Contains(URLSecrets(raw), "hunter2x") {
			t.Errorf("URLSecrets(%q) = %v", raw, URLSecrets(raw))
		}
		if got := redact(raw); strings.Contains(got, "hunter2x") || !strings.Contains(got, "git.example") {
			t.Errorf("redact(%q) = %q", raw, got)
		}
		if got := URLHost(raw); got != "git.example" {
			t.Errorf("URLHost(%q) = %q", raw, got)
		}
	}
	if got := URLSecrets("https://user:a%2Fb%2Fc%2Fd@git.example/x.git"); !slices.Contains(got, "a/b/c/d") || !slices.Contains(got, "a%2Fb%2Fc%2Fd") {
		t.Errorf("escaped password: %v", got)
	}
	for _, raw := range []string{"https://git.example/x.git", "ssh://git@git.example/x.git", "git@git.example:x.git"} {
		if got := URLSecrets(raw); len(got) != 0 {
			t.Errorf("URLSecrets(%q) = %v, want none", raw, got)
		}
	}
}
