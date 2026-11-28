package main

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/login"
)

func TestSessionImportRejectsUnsafeFormsBeforeStorageOrValidation(t *testing.T) {
	g, _ := fixture(t, false)
	g.expectedEmail = "target@example.com"
	store := &fakeSnapshotStore{}
	g.store = store
	var calls atomic.Int32
	g.resume = func(context.Context, *login.SessionSnapshot, login.ResumeOptions) (*login.Result, error) {
		calls.Add(1)
		return nil, errors.New("must not run")
	}
	valid := url.Values{"csrf": {g.csrf}, "cookie": {"hatch_sess=f000001"}}
	if setupPost(g, "/setup/import-session", url.Values{"cookie": {"hatch_sess=f000001"}}, "http://"+listenAddress).Code != 403 {
		t.Fatal("missing CSRF accepted")
	}
	if setupPost(g, "/setup/import-session", valid, "https://other.example").Code != 403 {
		t.Fatal("cross-site import accepted")
	}
	for _, raw := range []string{"", "hatch_vml=f000002", "hatch_sess=" + "x\r\nOther: y", "hatch_sess=x; other_cookie=y", "hatch_sess=x; hatch_sess=y", "hatch_sess", "hatch_sess=" + strings.Repeat("x", 32<<10)} {
		if res := setupPost(g, "/setup/import-session", url.Values{"csrf": {g.csrf}, "cookie": {raw}}, "http://"+listenAddress); res.Code != 400 {
			t.Fatal("invalid Muse session was accepted")
		}
	}
	if calls.Load() != 0 || store.saveCalls != 0 || g.snapshot != nil {
		t.Fatal("invalid import reached persistence or session validation")
	}
}

func TestSessionImportSavesOnlyTargetCookiesAndRequiresRealValidation(t *testing.T) {
	for _, success := range []bool{false, true} {
		name := "rejected"
		if success {
			name = "validated"
		}
		t.Run(name, func(t *testing.T) {
			g, client := fixture(t, false)
			g.expectedEmail = "target@example.com"
			store := &fakeSnapshotStore{}
			g.store = store
			var loginCalls, resumeCalls atomic.Int32
			g.login = func(context.Context, login.Options) (*login.Result, error) {
				loginCalls.Add(1)
				return nil, errors.New("OTP must not run")
			}
			started, release := make(chan struct{}), make(chan struct{})
			g.resume = func(ctx context.Context, snapshot *login.SessionSnapshot, _ login.ResumeOptions) (*login.Result, error) {
				resumeCalls.Add(1)
				store.mu.Lock()
				saved := store.saved != nil
				store.mu.Unlock()
				if !saved || snapshot.Email != g.expectedEmail || snapshot.IdentityVerified || len(snapshot.Cookies) != 2 || snapshot.Cookies["hatch_sess"] != "f000001" || snapshot.Cookies["hatch_vml"] != "f000002" || len(snapshot.CookieExpires) != 0 {
					t.Error("import altered account scope or claimed validation")
				}
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if !success {
					return nil, &login.Error{Stage: "session_check", Code: "upstream_error", HTTPStatus: 401}
				}
				return &login.Result{Email: g.expectedEmail, Cookies: snapshot.Cookies, ValidationMethod: "session_endpoint"}, nil
			}
			res := setupPost(g, "/setup/import-session", url.Values{"csrf": {g.csrf}, "cookie": {"hatch_sess=f000001; hatch_vml=f000002"}, "email": {"other@example.com"}}, "http://"+listenAddress)
			if res.Code != 202 {
				t.Fatal("valid scoped import did not start validation")
			}
			<-started
			if g.currentState() == "ready" {
				t.Fatal("unverified import opened the model API")
			}
			if request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`, true).Code != 503 {
				t.Fatal("model accepted an unvalidated import")
			}
			close(release)
			want := "session_unverified"
			if success {
				want = "ready"
			}
			waitState(t, g, want)
			if loginCalls.Load() != 0 || resumeCalls.Load() != 1 || client.calls.Load() != 0 {
				t.Fatal("session import called OTP or a model")
			}
			status := request(g, "GET", "/setup/status", "", false).Body.String()
			for _, secret := range []string{"f000001", "f000002", "target@example.com", "other@example.com"} {
				if strings.Contains(status, secret) {
					t.Fatal("session import status leaked private data")
				}
			}
		})
	}
}
