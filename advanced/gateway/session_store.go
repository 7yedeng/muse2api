package main

import (
	"context"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

type snapshotStore interface {
	Save(context.Context, *login.SessionSnapshot) error
	Load(context.Context) (*login.SessionSnapshot, error)
}
type resumeFunc func(context.Context, *login.SessionSnapshot, login.ResumeOptions) (*login.Result, error)

func cloneSnapshot(snapshot *login.SessionSnapshot) *login.SessionSnapshot {
	if snapshot == nil {
		return nil
	}
	copy := *snapshot
	copy.Cookies = cloneMap(snapshot.Cookies)
	copy.CookieExpires = cloneMap(snapshot.CookieExpires)
	return &copy
}

func snapshotFromResult(result *login.Result) *login.SessionSnapshot {
	return &login.SessionSnapshot{Email: result.Email, Cookies: cloneMap(result.Cookies), CookieExpires: cloneMap(result.CookieExpires), AccountID: result.AccountID, IdentityVerified: result.IdentityVerified}
}

func (g *gateway) captureSnapshot(snapshot *login.SessionSnapshot) {
	if snapshot == nil || snapshot.Cookies["hatch_sess"] == "" {
		return
	}
	snapshot = cloneSnapshot(snapshot)
	g.mu.Lock()
	if g.expectedEmail != "" && snapshot.Email != g.expectedEmail {
		g.snapshot = nil
		g.sessionSaved = false
		g.sessionStoreState = "account_mismatch"
		g.mu.Unlock()
		return
	}
	g.snapshot = snapshot
	g.sessionSaved = false
	store := g.store
	if store == nil {
		g.sessionStoreState = "memory_only"
		g.mu.Unlock()
		return
	}
	g.sessionStoreState = "saving"
	g.mu.Unlock()
	g.storeMu.Lock()
	err := store.Save(g.ctx, cloneSnapshot(snapshot))
	g.storeMu.Unlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.snapshot != snapshot {
		return
	}
	if err != nil {
		g.sessionStoreState = "save_failed"
		return
	}
	g.sessionSaved = true
	g.sessionStoreState = "saved"
}

func (g *gateway) restoreStoredSession() bool {
	g.mu.Lock()
	store := g.store
	g.mu.Unlock()
	if store == nil {
		return false
	}
	g.storeMu.Lock()
	snapshot, err := store.Load(g.ctx)
	g.storeMu.Unlock()
	g.mu.Lock()
	if err != nil {
		g.sessionStoreState = "load_failed"
		g.mu.Unlock()
		return false
	}
	if snapshot == nil {
		g.sessionStoreState = "empty"
		g.mu.Unlock()
		return false
	}
	if g.expectedEmail != "" && snapshot.Email != g.expectedEmail {
		g.snapshot = nil
		g.sessionSaved = false
		g.sessionStoreState = "account_mismatch"
		g.mu.Unlock()
		return false
	}
	g.snapshot = cloneSnapshot(snapshot)
	g.sessionSaved = true
	g.sessionStoreState = "loaded"
	g.mu.Unlock()
	return g.startResume(snapshot)
}

func (g *gateway) startResume(snapshot *login.SessionSnapshot) bool {
	return g.startResumeWithStore(snapshot, false)
}

func (g *gateway) startResumeWithStore(snapshot *login.SessionSnapshot, persist bool) bool {
	if snapshot == nil || snapshot.Cookies["hatch_sess"] == "" {
		return false
	}
	if g.expectedEmail != "" && snapshot.Email != g.expectedEmail {
		return false
	}
	snapshot = cloneSnapshot(snapshot)
	g.mu.Lock()
	if g.busy || g.loginCancel != nil {
		g.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithTimeout(g.ctx, time.Minute)
	g.loginCancel = cancel
	g.snapshot = cloneSnapshot(snapshot)
	g.account = nil
	g.state, g.stage, g.loginError = "checking_session", "resuming", ""
	g.validationMethod = "session_endpoint"
	g.identityVerified, g.loginDiagnostics = false, nil
	g.mu.Unlock()
	go func() {
		defer cancel()
		if persist {
			g.captureSnapshot(snapshot)
		}
		result, err := g.resume(ctx, snapshot, login.ResumeOptions{Proxy: g.proxy, Timeout: time.Minute, OnStage: func(stage string) { g.mu.Lock(); g.stage = stage; g.mu.Unlock() }})
		g.mu.Lock()
		g.loginCancel = nil
		if err != nil || result == nil || result.Cookies["hatch_sess"] == "" {
			g.state, g.loginError = "session_unverified", safeLoginError(err)
			g.loginDiagnostics = safeLoginDiagnostics(err)
			g.mu.Unlock()
			return
		}
		g.account = &muse.Account{ID: "local-" + randomID(), Cookies: cloneMap(result.Cookies), CookieExpires: cloneMap(result.CookieExpires), Proxy: g.proxy}
		g.creativeBindingID = creativeWorkspaceBinding(result)
		g.creativeWorkspaceID = result.WorkspaceID
		g.state, g.stage, g.loginError = "ready", "authenticated", ""
		g.identityVerified = result.IdentityVerified
		g.validationMethod = safeLoginLabel(result.ValidationMethod, "session_endpoint", "native_auth_check")
		g.mu.Unlock()
		g.captureSnapshot(snapshotFromResult(result))
	}()
	return true
}
