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

func TestConfiguredTargetRejectsOtherAccountBeforeLoginOrResume(t *testing.T) {
	g, _ := fixture(t, false)
	g.expectedEmail = "target@example.com"
	var calls atomic.Int32
	g.login = func(context.Context, login.Options) (*login.Result, error) {
		calls.Add(1)
		return nil, errors.New("must not run")
	}
	g.resume = func(context.Context, *login.SessionSnapshot, login.ResumeOptions) (*login.Result, error) {
		calls.Add(1)
		return nil, errors.New("must not run")
	}
	wrong := &login.SessionSnapshot{Email: "other@example.com", Cookies: map[string]string{"hatch_sess": "synthetic-session"}}
	g.store = &fakeSnapshotStore{loaded: wrong}
	if g.restoreStoredSession() || g.startResume(wrong) {
		t.Fatal("snapshot for another account entered validation")
	}
	res := setupPost(g, "/setup/start", url.Values{"csrf": {g.csrf}, "email": {"other@example.com"}}, "http://"+listenAddress)
	if res.Code != 400 || calls.Load() != 0 {
		t.Fatal("non-target email reached authentication")
	}
	g.captureSnapshot(wrong)
	if g.snapshot != nil || g.sessionSaved || g.sessionStoreState != "account_mismatch" {
		t.Fatal("non-target snapshot retained as current credentials")
	}
	status := request(g, "GET", "/setup/status", "", false).Body.String()
	if strings.Contains(status, g.expectedEmail) || strings.Contains(status, "other@example.com") || strings.Contains(status, "synthetic-session") {
		t.Fatal("target-account status exposed identity or credential")
	}
	page := request(g, "GET", "/setup", "", false).Body.String()
	if !strings.Contains(page, `value="target@example.com"`) {
		t.Fatal("local account form did not prefill the configured target")
	}
}

func TestHTTP200DiagnosticKeepsCodeAndPublicState(t *testing.T) {
	err := &login.Error{Stage: "session_check", Code: "missing_vm_id", HTTPStatus: 200, SessionStatus: "assigned", RegistrationState: "not_required", ExplicitAuthenticatedState: "absent"}
	message := safeLoginError(err)
	value := safeLoginDiagnostics(err)
	if !strings.Contains(message, "missing_vm_id") || value["code"] != "missing_vm_id" || value["session_status"] != "assigned" || value["registration_state"] != "not_required" || value["explicit_authenticated_state"] != "absent" {
		t.Fatal("safe status hid the HTTP200 failure or public registration enum")
	}
	err.RegistrationState = "private@example.com"
	if safeLoginDiagnostics(err)["registration_state"] != "unknown" {
		t.Fatal("registration state accepted an identity string")
	}
}
