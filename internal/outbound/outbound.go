// Package outbound is the transport of SkyMail's outgoing HTTP (the
// platform's internal observability contract, §2.2 and §2.3): a client span
// and W3C traceparent on every request; X-Request-Id only to the platform's
// own services (core, SkyNotify, Keycloak, SkyMail's API), never to a third
// party (Microsoft's login and Graph), as the contract says ("servisler
// arası").
package outbound

import (
	"net/http"

	"github.com/skylab-kulubu/skykit-go/obs"
)

// Ours is the transport to the platform's own services: skykit-go's
// obs.Transport over base (nil is http.DefaultTransport).
func Ours(base http.RoundTripper) http.RoundTripper {
	return obs.Transport(base)
}

// ThirdParty is the transport to a service outside the platform: obs's
// client span and traceparent, without X-Request-Id.
func ThirdParty(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return obs.Transport(withoutRequestID{base})
}

// withoutRequestID takes X-Request-Id off a request (obs.Transport puts the
// context's on the clone it hands here).
type withoutRequestID struct{ base http.RoundTripper }

func (t withoutRequestID) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get(obs.RequestIDHeader) == "" {
		return t.base.RoundTrip(req)
	}
	out := req.Clone(req.Context())
	out.Header.Del(obs.RequestIDHeader)
	return t.base.RoundTrip(out)
}
