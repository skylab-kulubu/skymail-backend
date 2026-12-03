// Package imageproxy fetches a message's remote images for its reader (SPEC
// §6.6, ticket 23's 03.12 decision): the reader's browser never reaches the
// sender's server, so a tracking pixel learns neither the reader's address
// nor their browser, and the page's policy needs no remote image source.
//
// It fetches only what a message the caller sees asks for, never an address
// the client names. It reaches the public internet only: every address a
// name resolves to is checked when the connection is made (a name that
// resolves to a private address, or changes to one, is refused), on ports
// 80 and 443, through no proxy, with no cookie, no referrer and a plain
// client name. What comes back must be a PNG, JPEG, GIF or WebP image by
// its own bytes, at most MaxBytes.
package imageproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/hosts"
)

// MaxBytes bounds one image.
const MaxBytes = 5 << 20

// Timeout bounds one fetch, redirects included.
const Timeout = 10 * time.Second

// maxRedirects bounds the redirects followed.
const maxRedirects = 3

// UserAgent names the client to the remote server, and nothing of the
// reader.
const UserAgent = "SkyMail-ImageProxy/1.0"

// Types are the image types served, by what http.DetectContentType reads
// from the bytes. SVG is not among them: opened alone it runs script.
var Types = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// ErrRefused says the image was not fetched or not served: an address that
// is not the public internet, a scheme or port other than http(s) 80/443,
// too many redirects, an answer that is not an image of Types, too large,
// or the server's refusal. Which one is not told to the client.
var ErrRefused = errors.New("imageproxy: the image cannot be served")

// ErrClubHost is a refusal for an address on the club's own domain, however
// spelled, first or after a redirect: the proxy never fetches from its
// neighbours.
var ErrClubHost = fmt.Errorf("%w: the club's own host", ErrRefused)

// Image is a fetched image.
type Image struct {
	ContentType string
	Data        []byte
}

// Proxy fetches remote images. Make it with New.
type Proxy struct {
	client *http.Client
}

// Option changes a Proxy.
type Option func(*options)

type options struct {
	allow func(netip.AddrPort) bool
}

// WithAllow replaces the check of the address and port connected to (tests
// reach a local server with it).
func WithAllow(allow func(netip.AddrPort) bool) Option {
	return func(o *options) { o.allow = allow }
}

// PublicWeb is the default check: a public address (Public), port 80 or
// 443.
func PublicWeb(ap netip.AddrPort) bool {
	return Public(ap.Addr()) && (ap.Port() == 80 || ap.Port() == 443)
}

// New is a proxy to the public internet.
func New(opts ...Option) *Proxy {
	o := options{allow: PublicWeb}
	for _, opt := range opts {
		opt(&o)
	}
	dialer := &net.Dialer{
		Timeout: Timeout,
		// The address checked is the one connected to, after resolution:
		// a name cannot point the proxy inside.
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !o.allow(netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())) {
				return ErrRefused
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   Timeout,
		ResponseHeaderTimeout: Timeout,
	}
	return &Proxy{client: &http.Client{
		Transport: transport,
		Timeout:   Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects || !webAddress(req.URL) {
				return ErrRefused
			}
			if err := offClub(req.URL); err != nil {
				return err
			}
			// Nothing of the page that linked it.
			req.Header.Del("Referer")
			return nil
		},
	}}
}

// webAddress is an http or https address without credentials (the port is
// checked when connecting).
func webAddress(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// offClub refuses an address whose host, as DNS reads it, is the club's
// domain or one of its hosts, or is no host name at all.
func offClub(u *url.URL) error {
	host, ok := hosts.Canonical(u.Hostname())
	if !ok {
		return ErrRefused
	}
	if hosts.Club(host) {
		return ErrClubHost
	}
	return nil
}

// Fetch gets the image at raw.
func (p *Proxy) Fetch(ctx context.Context, raw string) (Image, error) {
	u, err := url.Parse(raw)
	if err != nil || !webAddress(u) {
		return Image{}, ErrRefused
	}
	if err := offClub(u); err != nil {
		return Image{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Image{}, ErrRefused
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "image/png,image/jpeg,image/gif,image/webp")
	resp, err := p.client.Do(req)
	if err != nil {
		return Image{}, fmt.Errorf("%w: %w", ErrRefused, unwrapURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Image{}, ErrRefused
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil || len(data) > MaxBytes || len(data) == 0 {
		return Image{}, ErrRefused
	}
	kind := http.DetectContentType(data)
	for _, t := range Types {
		if kind == t {
			return Image{ContentType: t, Data: data}, nil
		}
	}
	return Image{}, ErrRefused
}

// unwrapURL drops the address from a client error: it is the sender's, and
// may be personal.
func unwrapURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// blocked are the ranges that are not the public internet beyond what
// netip's own checks name: this host, carrier-grade NAT, IETF protocol
// assignments, benchmarking, documentation, reserved, NAT64, 6to4 and its
// relay, IPv4-compatible and IPv4-translated IPv6 (each can carry a private
// IPv4 address), Teredo, site-local, discard.
var blocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("2001::/23"),
}

// Public says whether a is an address of the public internet: not
// loopback, private, link-local, multicast, unspecified or any of blocked.
func Public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	if a.Is4() && a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return false
	}
	for _, p := range blocked {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
