package registry

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeDNS answers every A query with ip and every other query with no data.
// It returns a resolver that sends all lookups to it.
func fakeDNS(t *testing.T, ip net.IP) *net.Resolver {
	t.Helper()
	pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:n]
			end := 12 // skip the header, then the question name
			for end < n && q[end] != 0 {
				end += int(q[end]) + 1
			}
			end += 5 // the root label, QTYPE and QCLASS
			if end > n {
				continue
			}
			isA := q[end-4] == 0 && q[end-3] == 1
			resp := append([]byte{}, q[:end]...)
			resp[2], resp[3] = 0x81, 0x80 // response, recursion desired and available
			resp[6], resp[7] = 0, 0       // answers
			resp[8], resp[9], resp[10], resp[11] = 0, 0, 0, 0
			if isA {
				resp[7] = 1
				resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
				resp = append(resp, ip.To4()...)
			}
			_, _ = pc.WriteTo(resp, from)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
}

// loopbackServer is a server on 127.0.0.1 that records whether it was reached.
func loopbackServer(t *testing.T) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
		_, _ = w.Write([]byte("internal"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hit
}

// A registry name that is allowlisted but resolves (DNS rebinding, a hostile
// record) to loopback must be refused at the dial, and never reach the server.
func TestGuardRefusesHostnameResolvingToLoopback(t *testing.T) {
	srv, hit := loopbackServer(t)
	u, _ := url.Parse(srv.URL)
	host := "rebind.test"
	allow := map[string]bool{host: true, host + ":" + u.Port(): true}
	rt := guardedTransportWith(allow, fakeDNS(t, net.IPv4(127, 0, 0, 1)))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+":"+u.Port()+"/", http.NoBody)
	if _, err := rt.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v, want the dial refused", err)
	}
	if hit.Load() {
		t.Fatal("the loopback server was reached through an allowlisted name")
	}
}

// The check is on the address, so it also stops a redirect whose target is
// loopback. The first hop is stubbed (a public registry cannot be dialled in a
// test); every later hop goes through the real guard, as redirects do in
// remote.Head, which follows them with the same transport.
func TestGuardRefusesRedirectToLoopback(t *testing.T) {
	srv, hit := loopbackServer(t)
	guard := guardedTransport(map[string]bool{"registry.test": true})
	first := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "registry.test" {
			return guard.RoundTrip(req)
		}
		return &http.Response{
			StatusCode: http.StatusFound, Status: "302 Found", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Location": []string{srv.URL + "/blob"}}, Body: http.NoBody, Request: req,
		}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://registry.test/v2/", http.NoBody)
	_, err := (&http.Client{Transport: first}).Do(req)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v, want the redirect target refused", err)
	}
	if hit.Load() {
		t.Fatal("the redirect reached the loopback server")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Allowlisting a host by name admits private addresses at the dial, and only
// those: loopback, link-local and friends stay refused.
func TestDialControlAllowsPrivateOnlyForAllowlistedHosts(t *testing.T) {
	for _, tc := range []struct {
		address  string
		explicit bool
		refused  bool
	}{
		{"10.1.2.3:5000", true, false},
		{"10.1.2.3:5000", false, true},
		{"100.64.0.1:443", true, false},
		{"8.8.8.8:443", false, false},
		{"127.0.0.1:5000", true, true},
		{"[::1]:5000", true, true},
		{"169.254.169.254:80", true, true},
		{"not-an-ip:80", true, true}, // anything the dialer did not resolve is refused
	} {
		err := dialControl(tc.explicit)("tcp", tc.address, nil)
		if (err != nil) != tc.refused {
			t.Errorf("control(%s, explicit=%t) = %v, refused want %t", tc.address, tc.explicit, err, tc.refused)
		}
	}
}
