package imageproxy_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
)

var png = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 32)...)

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"93.184.215.14":          true,
		"2606:4700:4700::1111":   true,
		"127.0.0.1":              false,
		"10.1.2.3":               false,
		"172.18.0.5":             false,
		"192.168.1.1":            false,
		"169.254.169.254":        false,
		"100.64.0.1":             false,
		"0.0.0.0":                false,
		"0.1.2.3":                false,
		"224.0.0.1":              false,
		"255.255.255.255":        false,
		"198.18.0.1":             false,
		"::1":                    false,
		"::":                     false,
		"fe80::1":                false,
		"fd00::1":                false,
		"::ffff:127.0.0.1":       false,
		"::ffff:10.0.0.1":        false,
		"64:ff9b::a00:1":         false,
		"2002:a00:1::":           false,
		"::ffff:93.184.215.14":   true,
		"2001:db8::1":            false,
		"ff02::1":                false,
		"2001:0:4136:e378::1":    false,
		"240.0.0.1":              false,
		"192.0.0.8":              false,
		"203.0.113.7":            false,
		"64:ff9b:1::a00:1":       false,
		"100::1":                 false,
		"2a00:1450:4001:80b::e":  true,
		"2001:4860:4860::8888":   true,
		"8.8.8.8":                true,
		"::ffff:169.254.169.254": false,
		"::8.8.8.8":              false,
		"::ffff:0:808:808":       false,
		"fec0::1":                false,
		"2001:2::1":              false,
		"2001:1ff::1":            false,
		"192.88.99.1":            false,
		"2001:200::1":            true,
	} {
		if got := imageproxy.Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %v, want %v", addr, got, want)
		}
	}
}

// local is a server on this machine; the default proxy must not reach it.
func local(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func TestTheDefaultProxyReachesNothingInside(t *testing.T) {
	hits := 0
	srv := local(t, func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(png)
	})
	p := imageproxy.New()
	for _, raw := range []string{
		srv.URL + "/a.png",
		strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/a.png",
		"http://[::1]/a.png",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/a.png",
		"ftp://example.com/a.png",
		"file:///etc/passwd",
		"https://user:pass@example.com/a.png",
		"/v1/metrics",
	} {
		if _, err := p.Fetch(context.Background(), raw); !errors.Is(err, imageproxy.ErrRefused) {
			t.Errorf("%s: %v", raw, err)
		}
	}
	if hits != 0 {
		t.Fatalf("the local server was reached %d times", hits)
	}
}

func TestFetchServesImagesOnly(t *testing.T) {
	var got *http.Request
	srv := local(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		switch r.URL.Path {
		case "/a.png":
			// The server's word is not taken: the bytes say PNG.
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write(png)
		case "/page":
			_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
		case "/a.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`))
		case "/big":
			_, _ = w.Write(append(png, bytes.Repeat([]byte{0}, imageproxy.MaxBytes)...))
		case "/gone":
			http.NotFound(w, r)
		case "/hop":
			http.Redirect(w, r, "/a.png", http.StatusFound)
		case "/inside":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/club":
			http.Redirect(w, r, "http://img\uff0eyildizskylab.com./p.png", http.StatusFound)
		}
	})
	// A proxy that may reach this test's own server, nothing else inside.
	port := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://")).Port()
	p := imageproxy.New(imageproxy.WithAllow(func(ap netip.AddrPort) bool {
		return (ap.Addr().IsLoopback() && ap.Port() == port) || imageproxy.PublicWeb(ap)
	}))
	img, err := p.Fetch(context.Background(), srv.URL+"/a.png")
	if err != nil || img.ContentType != "image/png" || !bytes.Equal(img.Data, png) {
		t.Fatalf("%+v %v", img, err)
	}
	if got.Header.Get("User-Agent") != imageproxy.UserAgent || got.Header.Get("Cookie") != "" || got.Header.Get("Referer") != "" {
		t.Fatalf("headers %v", got.Header)
	}
	if img, err := p.Fetch(context.Background(), srv.URL+"/hop"); err != nil || img.ContentType != "image/png" {
		t.Fatalf("a redirect: %+v %v", img, err)
	}
	// The club's own hosts, however spelled, first or after a redirect:
	// refused before any lookup.
	for _, raw := range []string{"https://e.yildizskylab.com/p.png", "https://E.YILDIZSKYLAB.COM./p.png", "https://e\uff0eyildizskylab.com/p.png",
		"https://\uff45.yildizskylab.com/p.png", "https://e.yildiz\u00adskylab.com/p.png", srv.URL + "/club"} {
		if _, err := p.Fetch(context.Background(), raw); !errors.Is(err, imageproxy.ErrClubHost) {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, path := range []string{"/page", "/a.svg", "/big", "/gone", "/inside", "/loop"} {
		if _, err := p.Fetch(context.Background(), srv.URL+path); !errors.Is(err, imageproxy.ErrRefused) {
			t.Errorf("%s: %v", path, err)
		}
	}
}
