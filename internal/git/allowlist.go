package git

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// allowEntry is one parsed source allow-list entry (R-AUTH.3). Zero fields match
// anything.
type allowEntry struct {
	scheme string // "https", "ssh", or "" for both
	user   string
	host   string
	port   int    // 0 means the scheme's default when scheme or path is set
	path   string // cleaned, without trailing slash
	// subdomains is set for bare host entries, which also match subdomains.
	subdomains bool
}

// ValidateAllowList reports the first malformed operator allow-list entry.
func ValidateAllowList(entries []string) error {
	_, err := parseAllowList(entries)
	return err
}

// parseAllowList parses operator source allow-list entries. An entry is a host
// ("github.com", matching it and its subdomains) or a URL prefix: an optional
// scheme, a host and a path ("https://github.com/acme", "github.com/acme",
// "git@github.com:acme"). A prefix matches the exact host and whole path
// segments, so it never covers look-alikes such as "github.com.evil.example" or
// "/acme-evil".
func parseAllowList(entries []string) ([]allowEntry, error) {
	out := make([]allowEntry, 0, len(entries))
	for _, raw := range entries {
		e, err := parseAllowEntry(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("source allow-list entry %q: %w", redact(raw), err)
		}
		out = append(out, e)
	}
	return out, nil
}

func parseAllowEntry(raw string) (allowEntry, error) {
	var e allowEntry
	rest := raw
	if scheme, after, ok := strings.Cut(raw, "://"); ok {
		e.scheme, rest = strings.ToLower(scheme), after
		if _, ok := allowedSchemes[e.scheme]; !ok {
			return e, fmt.Errorf("scheme %q is not supported (use https or ssh)", scheme)
		}
	}

	authority := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		authority = rest[:i]
	}
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		e.user, rest = authority[:i], rest[i+1:]
	}

	end := strings.IndexAny(rest, ":/")
	if strings.HasPrefix(rest, "[") { // IPv6 literal
		end = strings.IndexByte(rest, ']') + 1
	}
	if end < 0 {
		end = len(rest)
	}
	host, tail := rest[:end], rest[end:]

	if after, ok := strings.CutPrefix(tail, ":"); ok {
		port, path, _ := strings.Cut(after, "/")
		n, err := strconv.ParseUint(port, 10, 16)
		switch {
		case err == nil:
			e.port, tail = int(n), "/"+path
			if path == "" && !strings.HasSuffix(after, "/") {
				tail = ""
			}
		case e.scheme == "": // scp-like: git@host:path
			e.scheme, tail = "ssh", "/"+strings.TrimPrefix(after, "/")
		default:
			return e, fmt.Errorf("invalid port %q", port)
		}
	}

	e.host = canonicalHost(host)
	if e.host == "" || strings.ContainsAny(e.host, "*?#% \t") {
		return e, fmt.Errorf("invalid host %q (wildcards are not supported; a bare host also matches its subdomains)", host)
	}
	path, err := url.PathUnescape(tail)
	if err != nil || !safePath(path) {
		return e, fmt.Errorf("invalid path %q", tail)
	}
	e.path = strings.TrimRight(path, "/")
	e.subdomains = e.scheme == "" && tail == ""
	return e, nil
}

// matches reports whether the source URL p is covered by the entry.
func (e allowEntry) matches(p parsedURL) bool {
	host := canonicalHost(p.host)
	if host != e.host && (!e.subdomains || !strings.HasSuffix(host, "."+e.host)) {
		return false
	}
	if e.scheme != "" && e.scheme != p.scheme() {
		return false
	}
	if e.user != "" && e.user != p.user {
		return false
	}
	switch {
	case e.port != 0:
		if p.port != e.port {
			return false
		}
	case !e.subdomains && p.port != defaultPort[p.kind]:
		return false
	}
	if e.path == "" {
		return true
	}
	return safePath(p.path) &&
		(p.path == e.path || p.path == e.path+".git" || strings.HasPrefix(p.path, e.path+"/"))
}

// safePath rejects decoded paths that a server could resolve to a different
// place than their text suggests: dot segments, backslashes, leftover escapes.
func safePath(path string) bool {
	if strings.ContainsAny(path, "\\%") {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// canonicalHost lowercases host and drops IPv6 brackets and the root dot.
func canonicalHost(host string) string {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// checkAllowList enforces the operator source allow-list (R-AUTH.3). An empty
// allow-list permits any host (operators are advised to set one).
func (c *Client) checkAllowList(p parsedURL) error {
	if c.allowListErr != nil {
		return wrapError(ReasonSourceNotAllowed, c.allowListErr, "the operator source allow-list is invalid")
	}
	if len(c.allowList) == 0 {
		return nil
	}
	for _, e := range c.allowList {
		if e.matches(p) {
			return nil
		}
	}
	return newError(ReasonSourceNotAllowed,
		fmt.Sprintf("source url %q is not permitted by the operator source allow-list", redact(p.raw)))
}
