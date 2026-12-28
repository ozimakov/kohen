package git

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
)

// transportKind classifies how a source URL is reached.
type transportKind int

const (
	transportHTTPS transportKind = iota
	transportSSH
	transportLocal // filesystem path / file:// — test fixtures only
)

// allowedSchemes is the scheme allow-list from R-AUTH.7. Only https and ssh may
// reach the network; every other scheme fails closed.
var allowedSchemes = map[string]transportKind{
	"https": transportHTTPS,
	"ssh":   transportSSH,
}

// defaultPort is the port used when a source URL names none.
var defaultPort = map[transportKind]int{transportHTTPS: 443, transportSSH: 22}

// parsedURL is the outcome of parsing and classifying a source URL.
type parsedURL struct {
	raw  string
	kind transportKind
	// Empty for local paths:
	host string // hostname without port or brackets
	port int
	user string
	path string // decoded, with a leading slash
}

func (p parsedURL) scheme() string {
	if p.kind == transportSSH {
		return "ssh"
	}
	return "https"
}

// Resolver resolves hostnames to IP addresses for the SSRF guard. It is
// satisfied by *net.Resolver; tests inject a fake to stay hermetic.
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// parseURL parses and classifies a source URL, honoring allowLocal for the
// filesystem transport used by fixtures. It performs syntactic classification
// only; network guards are applied by validate.
func parseURL(raw string, allowLocal bool) (parsedURL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedURL{}, newError(ReasonSourceNotAllowed, "source url is empty")
	}

	// Parse with go-git's own parser: a second parser could disagree with it on
	// which host "a:b@evil.example:repo" names, and the guards would then check
	// one host while go-git connects to another.
	ep, err := transport.NewEndpoint(trimmed)
	if err != nil {
		var ue *url.Error // its text repeats the URL, credentials included
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return parsedURL{}, wrapError(ReasonSourceNotAllowed, err, "invalid source url")
	}
	scheme := strings.ToLower(ep.Protocol)
	if scheme == "file" {
		if allowLocal {
			return parsedURL{raw: trimmed, kind: transportLocal}, nil
		}
		return parsedURL{}, newError(ReasonSourceNotAllowed,
			fmt.Sprintf("source url %q is a local path (use https:// or ssh://)", redact(raw)))
	}
	kind, ok := allowedSchemes[scheme]
	if !ok {
		return parsedURL{}, newError(ReasonSourceNotAllowed,
			fmt.Sprintf("scheme %q is not allowed (only https and ssh are permitted)", scheme))
	}
	p := parsedURL{
		raw:  trimmed,
		kind: kind,
		host: strings.TrimSuffix(strings.TrimPrefix(ep.Host, "["), "]"),
		port: ep.Port,
		user: ep.User,
		path: "/" + strings.TrimPrefix(ep.Path, "/"),
	}
	if p.host == "" {
		return parsedURL{}, newError(ReasonSourceNotAllowed, fmt.Sprintf("source url %q has no host", redact(raw)))
	}
	if p.port == 0 {
		p.port = defaultPort[kind]
	}
	return p, nil
}

// redact removes any inline userinfo (user:password@) from a URL so credentials
// never leak into error messages, status, or events (SPEC R8.3 / TM9).
func redact(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		if u.User != nil {
			u.User = url.User("redacted")
		}
		return u.String()
	}
	// scp form (user:password@host:path) or not a URL at all.
	if i := strings.LastIndex(raw, "@"); i >= 0 {
		return "redacted" + raw[i:]
	}
	return raw
}

// URLSecrets returns the credentials embedded in a source URL, as written and
// decoded, for registration with a redactor.
func URLSecrets(raw string) []string {
	ep, err := transport.NewEndpoint(strings.TrimSpace(raw))
	if err != nil {
		return nil
	}
	user, password := ep.User, ep.Password
	if password == "" {
		if _, after, ok := strings.Cut(user, ":"); ok { // scp form
			password = after
		} else if strings.EqualFold(ep.Protocol, "https") {
			password = user // https://TOKEN@host
		}
	}
	if password == "" {
		return nil
	}
	out := []string{password, url.QueryEscape(password), url.PathEscape(password)}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		_, written, ok := strings.Cut(u.User.String(), ":")
		if !ok {
			written = u.User.String()
		}
		out = append(out, written)
	}
	return out
}

// URLHost returns the lower-case host a source URL points at, or "".
func URLHost(raw string) string {
	ep, err := transport.NewEndpoint(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(ep.Host)
}

// RepoKey identifies the repository behind a URL regardless of protocol, port,
// credentials, letter case and ".git", or returns "" if raw is not a repository
// URL. Use it to find a repository, never to decide whether one is allowed.
func RepoKey(raw string) string {
	p, err := parseURL(raw, false)
	if err != nil {
		return ""
	}
	// Hosts for SSH over port 443, such as ssh.github.com and altssh.gitlab.com.
	host := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(p.host), "alt"), "ssh.")
	path := strings.TrimSuffix(strings.Trim(p.path, "/"), ".git")
	if path == "" {
		return ""
	}
	return host + "/" + strings.ToLower(path)
}

// validate applies the security guards to a parsed URL: SSRF IP guards
// (R-AUTH.7) and the operator source allow-list (R-AUTH.3). Local transport is
// exempt (fixtures only).
func (c *Client) validate(ctx context.Context, p parsedURL) error {
	if p.kind == transportLocal {
		return nil
	}
	// The allow-list first: a rejected host is not even looked up.
	if err := c.checkAllowList(p); err != nil {
		return err
	}
	return c.guardHost(ctx, p.host)
}

// guardHost rejects hosts that resolve to an address Kohen never connects to.
// Private RFC1918 ranges are intentionally allowed so that in-cluster git
// servers work. Hostnames are resolved only when a Resolver is configured;
// IP-literal hosts are always checked.
//
// It gives an early, readable answer. The DNS answer can change afterwards, so
// the address is checked again when dialing (guardedDialer).
func (c *Client) guardHost(ctx context.Context, host string) error {
	if ip := net.ParseIP(host); ip != nil {
		if why := blockedIP(ip, c.allowLoopback); why != "" {
			return newError(ReasonSourceNotAllowed, fmt.Sprintf("source host %q is a %s address", host, why))
		}
		return nil
	}
	if c.resolver == nil {
		return nil
	}
	addrs, err := c.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return wrapError(ReasonFetchFailed, err, "resolving source host %q", host)
	}
	for _, a := range addrs {
		if why := blockedIP(a.IP, c.allowLoopback); why != "" {
			return newError(ReasonSourceNotAllowed,
				fmt.Sprintf("source host %q resolves to a %s address", host, why))
		}
	}
	return nil
}

// metadataIPs are cloud metadata endpoints outside the link-local ranges.
var metadataIPs = []net.IP{
	net.ParseIP("fd00:ec2::254"),   // AWS, IPv6
	net.ParseIP("fd20:ce::254"),    // Google Cloud, IPv6
	net.ParseIP("100.100.100.200"), // Alibaba Cloud
}

// blockedIP names the range that makes ip off limits, or returns "" when Kohen
// may connect to it.
func blockedIP(ip net.IP, allowLoopback bool) string {
	switch {
	case ip.IsLoopback():
		if allowLoopback {
			return ""
		}
		return "loopback"
	case ip.IsUnspecified():
		return "unspecified"
	case ip.IsLinkLocalUnicast():
		return "link-local"
	case ip.IsMulticast():
		return "multicast"
	}
	for _, m := range metadataIPs {
		if ip.Equal(m) {
			return "cloud metadata"
		}
	}
	return ""
}
