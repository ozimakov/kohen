package git

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
)

func TestAuthMethodNilCredential(t *testing.T) {
	var c *Credential
	auth, cleanup, err := c.authMethod(parsedURL{kind: transportHTTPS})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	if auth != nil {
		t.Fatalf("expected anonymous (nil) auth, got %#v", auth)
	}
}

func TestAuthMethodHTTPS(t *testing.T) {
	t.Run("token with default username", func(t *testing.T) {
		auth, _, err := (&Credential{Password: "tok"}).authMethod(parsedURL{kind: transportHTTPS})
		if err != nil {
			t.Fatal(err)
		}
		ba, ok := auth.(*githttp.BasicAuth)
		if !ok {
			t.Fatalf("expected BasicAuth, got %T", auth)
		}
		if ba.Username != defaultHTTPSUsername || ba.Password != "tok" {
			t.Fatalf("got %s/%s", ba.Username, ba.Password)
		}
	})

	t.Run("explicit username", func(t *testing.T) {
		auth, _, err := (&Credential{Username: "u", Password: "p"}).authMethod(parsedURL{kind: transportHTTPS})
		if err != nil {
			t.Fatal(err)
		}
		ba := auth.(*githttp.BasicAuth)
		if ba.Username != "u" {
			t.Fatalf("username = %s", ba.Username)
		}
	})

	t.Run("no password is anonymous", func(t *testing.T) {
		auth, _, err := (&Credential{Username: "u"}).authMethod(parsedURL{kind: transportHTTPS})
		if err != nil {
			t.Fatal(err)
		}
		if auth != nil {
			t.Fatalf("expected anonymous, got %#v", auth)
		}
	})
}

func testRSAKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
}

func TestAuthMethodSSH(t *testing.T) {
	keyPEM := testRSAKeyPEM(t)

	t.Run("a private key is required", func(t *testing.T) {
		for _, c := range []*Credential{nil, {}} {
			_, _, err := c.authMethod(parsedURL{kind: transportSSH})
			if r, _ := ReasonOf(err); r != ReasonAuthFailed {
				t.Fatalf("reason = %v, want AuthFailed (err %v)", r, err)
			}
		}
	})

	t.Run("user comes from the url", func(t *testing.T) {
		c := &Credential{PrivateKey: keyPEM, InsecureIgnoreHostKey: true}
		for raw, want := range map[string]string{
			"ssh://deploy@git.example.com/x.git": "deploy",
			"deploy@git.example.com:x.git":       "deploy",
			"ssh://git.example.com/x.git":        "git",
		} {
			p, err := parseURL(raw, false)
			if err != nil {
				t.Fatal(err)
			}
			auth, _, err := c.authMethod(p)
			if err != nil {
				t.Fatal(err)
			}
			if got := auth.(*gitssh.PublicKeys).User; got != want {
				t.Errorf("user for %q = %q, want %q", raw, got, want)
			}
		}
	})

	t.Run("host key verification required by default", func(t *testing.T) {
		_, _, err := (&Credential{PrivateKey: keyPEM}).authMethod(parsedURL{kind: transportSSH})
		if err == nil {
			t.Fatal("expected error without known_hosts")
		}
		if r, _ := ReasonOf(err); r != ReasonAuthFailed {
			t.Fatalf("reason = %v, want AuthFailed", r)
		}
	})

	t.Run("insecure ignore host key", func(t *testing.T) {
		auth, cleanup, err := (&Credential{PrivateKey: keyPEM, InsecureIgnoreHostKey: true}).authMethod(parsedURL{kind: transportSSH})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cleanup() }()
		if auth == nil {
			t.Fatal("expected auth method")
		}
	})

	t.Run("invalid key fails", func(t *testing.T) {
		_, _, err := (&Credential{PrivateKey: []byte("not a key")}).authMethod(parsedURL{kind: transportSSH})
		if r, _ := ReasonOf(err); r != ReasonAuthFailed {
			t.Fatalf("reason = %v, want AuthFailed (err %v)", r, err)
		}
	})
}
