package git

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	transportclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"golang.org/x/net/proxy"
)

// maxRedirects caps HTTP redirects go-git will follow before failing closed.
const maxRedirects = 10

const dialTimeout = 30 * time.Second

// guardedDialer refuses to connect to blocked addresses (R-AUTH.7 / TM5). It
// checks the address actually being connected to, after DNS resolution, so a
// name whose answer changes between Kohen's early check and the connection
// (DNS rebinding) gains nothing.
type guardedDialer struct {
	allowLoopback bool
	// isProxy exempts the operator's own egress proxy, which may well listen on
	// loopback. May be nil.
	isProxy func(addr string) bool
	// deadline, when set, bounds the whole life of the connection.
	deadline time.Time
}

func (d guardedDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d guardedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	nd := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	if d.isProxy == nil || !d.isProxy(addr) {
		nd.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			host, _, _ = strings.Cut(host, "%") // IPv6 zone
			if why := blockedIP(net.ParseIP(host), d.allowLoopback); why != "" {
				return newError(ReasonSourceNotAllowed, fmt.Sprintf("connection to %s address %s blocked", why, host))
			}
			return nil
		}
	}
	conn, err := nd.DialContext(ctx, network, addr)
	if err != nil || d.deadline.IsZero() {
		return conn, err
	}
	if err := conn.SetDeadline(d.deadline); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// proxyAddr is the host:port that a proxy URL is dialed at.
func proxyAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "socks5": "1080", "socks5h": "1080"}[strings.ToLower(u.Scheme)]
	}
	if port == "" {
		port = "80"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// clientKey carries the *Client a request belongs to: go-git's protocol handlers
// are process-wide, the policy they enforce is not.
type clientKey struct{}

func clientFrom(ctx context.Context) *Client {
	if c, ok := ctx.Value(clientKey{}).(*Client); ok {
		return c
	}
	return &Client{}
}

var installOnce sync.Once

// installTransports replaces go-git's process-wide HTTPS handler and registers
// the dialer SSH connections go through, so that both enforce R-AUTH.7.
func installTransports() {
	installOnce.Do(func() {
		transportclient.InstallProtocol("https", githttp.NewClient(newHTTPClient()))
		proxy.RegisterDialerType(sshDialerScheme, newSSHDialer)
	})
}

func newHTTPClient() *http.Client {
	var proxies sync.Map // proxy addresses in use
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		u, err := http.ProxyFromEnvironment(req)
		if u != nil {
			proxies.Store(proxyAddr(u), true)
		}
		return u, err
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return guardedDialer{
			allowLoopback: clientFrom(ctx).allowLoopback,
			isProxy:       func(a string) bool { _, ok := proxies.Load(a); return ok },
		}.DialContext(ctx, network, addr)
	}
	return &http.Client{
		// go-git requires an *http.Transport so it can apply per-fetch TLS
		// options (e.g. InsecureSkipTLS); a nil transport is rejected.
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			return clientFrom(req.Context()).guardRedirect(req.Context(), req.URL)
		},
	}
}

// guardRedirect subjects a redirect target to the same policy as the source URL
// itself: https only, source allow-list, and blocked addresses.
func (c *Client) guardRedirect(ctx context.Context, u *url.URL) error {
	if !strings.EqualFold(u.Scheme, "https") {
		return newError(ReasonSourceNotAllowed,
			fmt.Sprintf("redirect to non-https scheme %q blocked", u.Scheme))
	}
	target := *u
	target.Path = strings.TrimSuffix(u.Path, "/info/refs")
	target.RawPath, target.RawQuery, target.Fragment = "", "", ""
	p := parsedURL{
		raw:  target.String(),
		kind: transportHTTPS,
		host: u.Hostname(),
		port: defaultPort[transportHTTPS],
		path: target.Path,
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil {
			return newError(ReasonSourceNotAllowed, fmt.Sprintf("redirect to invalid port %q blocked", port))
		}
		p.port = n
	}
	if u.User != nil {
		p.user = u.User.Username()
	}
	return c.validate(ctx, p)
}

// sshDialerScheme is the pseudo proxy scheme that routes go-git's SSH
// connections through guardedDialer: go-git offers no other dial hook for SSH,
// and pinning the resolved address in the URL would break known_hosts checks.
const sshDialerScheme = "kohen-guarded"

const sshAllowLoopback = "loopback"

// proxyOptions returns the go-git proxy setting for a source. The deadline of
// ctx travels with it, because go-git does not apply ctx to SSH connections.
func (c *Client) proxyOptions(ctx context.Context, kind transportKind) transport.ProxyOptions {
	if kind != transportSSH {
		return transport.ProxyOptions{}
	}
	mode := "strict"
	if c.allowLoopback {
		mode = sshAllowLoopback
	}
	u := sshDialerScheme + "://" + mode
	if deadline, ok := ctx.Deadline(); ok {
		u += "?deadline=" + strconv.FormatInt(deadline.UnixNano(), 10)
	}
	return transport.ProxyOptions{URL: u}
}

// newSSHDialer builds the SSH dialer, still honoring ALL_PROXY / NO_PROXY.
func newSSHDialer(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
	d := guardedDialer{allowLoopback: u.Host == sshAllowLoopback}
	if v := u.Query().Get("deadline"); v != "" {
		ns, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, err
		}
		d.deadline = time.Unix(0, ns)
	}
	for _, name := range []string{"ALL_PROXY", "all_proxy"} {
		if env, err := url.Parse(os.Getenv(name)); err == nil && env.Host != "" {
			addr := proxyAddr(env)
			d.isProxy = func(a string) bool { return a == addr }
			break
		}
	}
	return proxy.FromEnvironmentUsing(d), nil
}
