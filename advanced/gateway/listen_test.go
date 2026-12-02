package main

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestListenAddressAcceptsOnlyNumericLoopbackAndValidExplicitPort(t *testing.T) {
	for _, address := range []string{"", "127.0.0.1:18688", "127.0.0.1:18690", "[::1]:18691"} {
		g, _ := fixture(t, false)
		if err := g.configureListenAddress(address); err != nil {
			t.Fatalf("valid listen address rejected: %q %v", address, err)
		}
	}
	for _, address := range []string{"localhost:18688", "example.org:18688", "0.0.0.0:18688", "[::]:18688", "192.0.2.1:18688", "127.0.0.1", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:+18688", "127.0.0.1:18688?x=1", "http://127.0.0.1:18688", "[::1%zone]:18688"} {
		g, _ := fixture(t, false)
		if err := g.configureListenAddress(address); err == nil {
			t.Fatalf("unsafe listen address accepted: %q", address)
		}
	}
}

func TestIndependentGatewayPortsKeepHostOriginAndCSRFBoundaries(t *testing.T) {
	a, _ := fixture(t, false)
	b, _ := fixture(t, false)
	if err := a.configureListenAddress("127.0.0.1:18690"); err != nil {
		t.Fatal(err)
	}
	if err := b.configureListenAddress("[::1]:18691"); err != nil {
		t.Fatal(err)
	}
	call := func(g *gateway, host, remote, method, path, origin, csrf string) *httptest.ResponseRecorder {
		body := ""
		if method == "POST" {
			body = url.Values{"csrf": {csrf}}.Encode()
		}
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		r.RemoteAddr = remote
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Forwarded-Host", g.listenHost)
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	for _, g := range []*gateway{a, b} {
		page := call(g, g.listenHost, "127.0.0.1:32100", "GET", "/setup", "", "")
		if page.Code != 200 || !strings.Contains(page.Body.String(), "http://"+g.listenHost+"/v1") {
			t.Fatalf("setup displayed the wrong slot origin: %d", page.Code)
		}
		if got := call(g, g.listenHost, "[::1]:32100", "POST", "/setup/key", "http://"+g.listenHost, g.csrf); got.Code != 200 {
			t.Fatalf("slot setup rejected its own origin: %d %s", got.Code, got.Body.String())
		}
		if got := call(g, g.listenHost, "127.0.0.1:32100", "POST", "/setup/key", "http://"+listenAddress, g.csrf); got.Code != 403 {
			t.Fatal("another port's Origin was accepted")
		}
		if got := call(g, g.listenHost, "127.0.0.1:32100", "POST", "/setup/key", "http://"+g.listenHost, "wrong-slot-csrf"); got.Code != 403 {
			t.Fatal("incorrect CSRF was accepted")
		}
		if got := call(g, listenAddress, "127.0.0.1:32100", "GET", "/health", "", ""); got.Code != 403 {
			t.Fatal("another slot's Host was accepted")
		}
		if got := call(g, g.listenHost, "192.0.2.1:32100", "GET", "/health", "", ""); got.Code != 403 {
			t.Fatal("forwarded loopback headers bypassed the remote boundary")
		}
	}
	if got := call(a, b.listenHost, "127.0.0.1:32100", "GET", "/health", "", ""); got.Code != 403 {
		t.Fatal("two slot instances shared a mutable Host boundary")
	}
}
