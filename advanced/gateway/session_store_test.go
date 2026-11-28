package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/login"
)

type fakeSnapshotStore struct {
	mu        sync.Mutex
	loaded    *login.SessionSnapshot
	saved     *login.SessionSnapshot
	saveErr   error
	loadErr   error
	saveCalls int
	loadCalls int
}

func (s *fakeSnapshotStore) Save(_ context.Context, snapshot *login.SessionSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveCalls++
	if s.saveErr != nil {
		return s.saveErr
	}
	s.saved = testStoredSnapshotCopy(snapshot)
	return nil
}

func (s *fakeSnapshotStore) Load(context.Context) (*login.SessionSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadCalls++
	return testStoredSnapshotCopy(s.loaded), s.loadErr
}

func testStoredSnapshotCopy(snapshot *login.SessionSnapshot) *login.SessionSnapshot {
	if snapshot == nil {
		return nil
	}
	copy := *snapshot
	copy.Cookies = make(map[string]string, len(snapshot.Cookies))
	for key, value := range snapshot.Cookies {
		copy.Cookies[key] = value
	}
	copy.CookieExpires = make(map[string]int64, len(snapshot.CookieExpires))
	for key, value := range snapshot.CookieExpires {
		copy.CookieExpires[key] = value
	}
	return &copy
}

func TestSessionStoreSaveFailureKeepsDetachedMemorySnapshot(t *testing.T) {
	g, _ := fixture(t, false)
	store := &fakeSnapshotStore{saveErr: errors.New("synthetic-store-secret")}
	g.store = store
	snapshot := &login.SessionSnapshot{Email: "synthetic@example.com", Cookies: map[string]string{"hatch_sess": "synthetic-session"}, CookieExpires: map[string]int64{"hatch_sess": 123}}
	g.captureSnapshot(snapshot)
	snapshot.Cookies["hatch_sess"] = "changed-by-caller"
	snapshot.CookieExpires["hatch_sess"] = 0
	g.mu.Lock()
	retained := g.snapshot != nil && g.snapshot != snapshot && g.snapshot.Cookies["hatch_sess"] == "synthetic-session" && g.snapshot.CookieExpires["hatch_sess"] == 123
	saved, state := g.sessionSaved, g.sessionStoreState
	g.mu.Unlock()
	if !retained || saved || state != "save_failed" {
		t.Fatal("failed private storage lost the in-memory session or falsely reported persistence")
	}
	status := request(g, "GET", "/setup/status", "", false).Body.String()
	if !strings.Contains(status, "save_failed") {
		t.Fatal("private storage failure is not visible in the safe local status")
	}
	for _, secret := range []string{"synthetic-store-secret", "synthetic-session", "synthetic@example.com", "changed-by-caller"} {
		if strings.Contains(status, secret) {
			t.Fatal("private storage failure exposed a session or helper error")
		}
	}
}

func TestStoredSessionFailureStaysUnverifiedWithoutLoginOrModel(t *testing.T) {
	g, client := fixture(t, false)
	store := &fakeSnapshotStore{loaded: &login.SessionSnapshot{Email: "synthetic@example.com", Cookies: map[string]string{"hatch_sess": "synthetic-session"}, CookieExpires: map[string]int64{}}}
	g.store = store
	var loginCalls, resumeCalls atomic.Int32
	g.login = func(context.Context, login.Options) (*login.Result, error) {
		loginCalls.Add(1)
		return nil, errors.New("login must not run")
	}
	g.resume = func(_ context.Context, snapshot *login.SessionSnapshot, _ login.ResumeOptions) (*login.Result, error) {
		resumeCalls.Add(1)
		if snapshot.Cookies["hatch_sess"] != "synthetic-session" {
			t.Error("restore did not use the privately loaded session")
		}
		return nil, &login.Error{Stage: "session_check", Code: "session_not_assigned", HTTPStatus: 200}
	}
	if !g.restoreStoredSession() {
		t.Fatal("stored session was not submitted for validation")
	}
	waitState(t, g, "session_unverified")
	g.mu.Lock()
	retained := g.snapshot != nil && g.snapshot.Cookies["hatch_sess"] == "synthetic-session"
	accountMissing := g.account == nil
	g.mu.Unlock()
	if !retained || !accountMissing || loginCalls.Load() != 0 || resumeCalls.Load() != 1 || client.calls.Load() != 0 {
		t.Fatal("failed session restore discarded the snapshot or silently authenticated/generated")
	}
	res := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`, true)
	if res.Code != 503 || client.calls.Load() != 0 {
		t.Fatal("an unverified restored session reached the model")
	}
}

func TestStoredSessionBecomesReadyOnlyAfterSuccessfulValidation(t *testing.T) {
	g, client := fixture(t, false)
	store := &fakeSnapshotStore{loaded: &login.SessionSnapshot{Email: "synthetic@example.com", Cookies: map[string]string{"hatch_sess": "synthetic-session"}, CookieExpires: map[string]int64{}}}
	g.store = store
	var loginCalls atomic.Int32
	g.login = func(context.Context, login.Options) (*login.Result, error) {
		loginCalls.Add(1)
		return nil, errors.New("login must not run")
	}
	started, validate := make(chan struct{}), make(chan struct{})
	g.resume = func(ctx context.Context, _ *login.SessionSnapshot, _ login.ResumeOptions) (*login.Result, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-validate:
			return &login.Result{Email: "synthetic@example.com", IdentityVerified: true, ValidationMethod: "session_endpoint", SessionStatus: "assigned", Cookies: map[string]string{"hatch_sess": "rotated-session"}, CookieExpires: map[string]int64{"hatch_sess": 456}}, nil
		}
	}
	if !g.restoreStoredSession() {
		t.Fatal("stored session was not restored")
	}
	<-started
	g.mu.Lock()
	beforeReady := g.state == "ready" || g.account != nil
	g.mu.Unlock()
	if beforeReady {
		t.Fatal("session became ready before server validation returned")
	}
	close(validate)
	waitState(t, g, "ready")
	g.mu.Lock()
	rotated := g.account != nil && g.account.Cookies["hatch_sess"] == "rotated-session" && g.account.CookieExpires["hatch_sess"] == 456
	method, identity := g.validationMethod, g.identityVerified
	g.mu.Unlock()
	if !rotated || method != "session_endpoint" || !identity || loginCalls.Load() != 0 || client.calls.Load() != 0 {
		t.Fatal("validated restore failed to install the checked session or invoked another operation")
	}
}
