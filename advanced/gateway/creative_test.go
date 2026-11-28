package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

const creativeOwnerA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const creativeOwnerB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type creativeObserved struct {
	mu                 sync.Mutex
	sessions, previous []string
	calls              atomic.Int32
}

func newCreativeFixture(t *testing.T) (*gateway, *fakeMediaClient, *creativeObserved) {
	t.Helper()
	g, f := mediaFixture(t)
	g.creativeBindingID = creativeWorkspaceBinding(&login.Result{SessionStatus: "assigned", WorkspaceID: "fixture-workspace"})
	g.creativeWorkspaceID = "fixture-workspace"
	if err := g.initCreative(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.creativeState().close)
	seen := &creativeObserved{}
	f.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
		opts := muse.TurnOptionsFromContext(ctx)
		call := seen.calls.Add(1)
		seen.mu.Lock()
		seen.sessions = append(seen.sessions, opts.SessionID)
		seen.previous = append(seen.previous, opts.PreviousMessageID)
		seen.mu.Unlock()
		if opts.SessionID == "" || opts.ExpectedWorkspaceID != "fixture-workspace" || opts.OnAccepted == nil {
			return nil, errors.New("missing native binding")
		}
		if err := opts.OnAccepted(fmt.Sprintf("ack-%d", call)); err != nil {
			return nil, &muse.NoRetry{Err: err}
		}
		name, mimeType, data := fmt.Sprintf("creative-%d.png", call), "image/png", imageBytes(t)
		if request.Kind == "video" {
			name, mimeType, data = fmt.Sprintf("creative-%d.mp4", call), "video/mp4", videoBytes()
		}
		if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), data, 0600); err != nil {
			return nil, err
		}
		return []muse.Media{{Filename: name, Mime: mimeType, Kind: request.Kind, Bytes: int64(len(data))}}, nil
	}
	return g, f, seen
}
func creativeRequest(g *gateway, method, path, owner, key, cid string, revision int64, body any) *httptest.ResponseRecorder {
	var encoded []byte
	if body != nil {
		encoded, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "http://"+listenAddress+path, bytes.NewReader(encoded))
	r.RemoteAddr = "127.0.0.1:23456"
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", "application/json")
	if owner != "" {
		r.Header.Set("X-Muse-Owner", owner)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if cid != "" {
		r.Header.Set("X-Muse-Conversation-Id", cid)
		if revision >= 0 {
			r.Header.Set("X-Muse-Expected-Revision", strconv.FormatInt(revision, 10))
		}
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}
func creativeJSON(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status=%d want=%d body=%s", w.Code, status, w.Body.String())
	}
	var out map[string]any
	if json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatal("invalid JSON")
	}
	return out
}
func createCreativeProject(t *testing.T, g *gateway, owner, key, chat string) string {
	t.Helper()
	out := creativeJSON(t, creativeRequest(g, "POST", "/v1/muse/conversations", owner, key, "", 0, map[string]any{"client_id": "test-runner", "client_chat_id": chat, "title": "fixture", "mode": "native", "input_mode": "delta"}), 201)
	return out["id"].(string)
}
func creativeFirstFile(t *testing.T, out map[string]any) string {
	t.Helper()
	return out["data"].([]any)[0].(map[string]any)["file_id"].(string)
}

func TestCreativeProjectImageEditVideoAndReplay(t *testing.T) {
	g, _, seen := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "project-create", "project-A")
	if seen.calls.Load() != 0 {
		t.Fatal("project creation submitted model")
	}
	firstInput := map[string]any{"model": "muse-image", "prompt": "first"}
	first := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "op-first", cid, 0, firstInput), 200)
	file := creativeFirstFile(t, first)
	edit := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/edits", creativeOwnerA, "op-edit", cid, 1, map[string]any{"model": "muse-image", "prompt": "make blue", "input_reference": []any{map[string]any{"file_id": file}}}), 200)
	if creativeFirstFile(t, edit) == file {
		t.Fatal("edit overwrote source")
	}
	video := creativeJSON(t, creativeRequest(g, "POST", "/v1/videos", creativeOwnerA, "op-video", cid, 2, map[string]any{"model": "muse-video", "prompt": "move slowly", "input_reference": []any{map[string]any{"file_id": file}}}), 202)
	videoID := video["id"].(string)
	creativeJSON(t, creativeRequest(g, "GET", "/v1/videos/"+videoID, creativeOwnerA, "", "mcv-"+strings.Repeat("e", 48), -1, nil), 404)
	creativeJSON(t, creativeRequest(g, "GET", "/v1/videos/"+videoID, creativeOwnerA, "", "bad", -1, nil), 400)
	deadline := time.Now().Add(3 * time.Second)
	for {
		v := creativeJSON(t, creativeRequest(g, "GET", "/v1/videos/"+videoID, creativeOwnerA, "", "", 0, nil), 200)
		if v["status"] == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("video did not complete")
		}
		time.Sleep(time.Millisecond)
	}
	replay := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "op-first", cid, 0, firstInput), 200)
	if creativeFirstFile(t, replay) != file || seen.calls.Load() != 3 {
		t.Fatal("same operation was replayed upstream")
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if len(seen.sessions) != 3 || seen.sessions[0] != seen.sessions[1] || seen.sessions[0] != seen.sessions[2] {
		t.Fatal("project did not preserve native SID")
	}
	if seen.previous[1] != "ack-1" || seen.previous[2] != "ack-2" {
		t.Fatal("prior ACK lineage lost")
	}
	op := g.creativeState().operationByKey(ownerHashForTest(creativeOwnerA), cid, "op-edit")
	if len(op.References) != 1 || op.References[0].FileID != file || op.References[0].SHA256 == "" {
		t.Fatal("asset lineage lost")
	}
	if strings.Contains(fmt.Sprint(first), g.creativeState().conversation(op.Owner, cid).NativeSID) {
		t.Fatal("native SID leaked")
	}
}
func ownerHashForTest(owner string) string {
	r := httptest.NewRequest("GET", "http://localhost", nil)
	r.Header.Set("X-Muse-Owner", owner)
	return ownerHash(r)
}

func TestCreativeOwnerProjectAndOperationIsolation(t *testing.T) {
	g, _, seen := newCreativeFixture(t)
	a := createCreativeProject(t, g, creativeOwnerA, "create-A", "same-local-id")
	b := createCreativeProject(t, g, creativeOwnerB, "create-A", "same-local-id")
	other := createCreativeProject(t, g, creativeOwnerA, "create-other", "another-local-id")
	if a == b || a == other {
		t.Fatal("project identity collision")
	}
	creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/conversations/"+a, creativeOwnerB, "", "", 0, nil), 404)
	input := map[string]any{"model": "muse-image", "prompt": "same prompt"}
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "shared-operation", a, 0, input), 200)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "shared-operation", other, 0, input), 409)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerB, "shared-operation", b, 0, input), 200)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "fresh-operation", other, 0, input), 200)
	if seen.calls.Load() != 3 {
		t.Fatal("isolation caused extra generation")
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if seen.sessions[0] == seen.sessions[1] || seen.sessions[0] == seen.sessions[2] {
		t.Fatal("different projects share SID")
	}
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "shared-operation", "", 0, input), 409)
}

func TestCreativeValidationAndCapabilityDoNotGenerate(t *testing.T) {
	g, _, seen := newCreativeFixture(t)
	creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/capabilities", creativeOwnerA, "", "", 0, nil), 200)
	creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/capabilities", "", "", "", 0, nil), 403)
	cid := createCreativeProject(t, g, creativeOwnerA, "create", "project")
	input := map[string]any{"model": "muse-image", "prompt": "test"}
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "", cid, 0, input), 400)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "op", cid, -1, input), 400)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "op", cid, 9, input), 409)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/chat/completions", creativeOwnerA, "op", cid, 0, map[string]any{"model": "muse-default", "messages": []any{map[string]string{"role": "user", "content": "test"}}}), 400)
	if seen.calls.Load() != 0 {
		t.Fatal("invalid request reached generator")
	}
}

type recoverableCreativeFake struct {
	*fakeMediaClient
	recoverCalls atomic.Int32
	recover      func() ([]muse.Media, error)
}

func (f *recoverableCreativeFake) RecoverMediaTurn(context.Context, *muse.Account, string, string, string, time.Duration) ([]muse.Media, error) {
	f.recoverCalls.Add(1)
	return f.recover()
}

func TestCreativeUnknownLookupRestartAndRecovery(t *testing.T) {
	g, f, seen := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "create", "project")
	original := f.generate
	f.generate = func(ctx context.Context, r muse.GenRequest) ([]muse.Media, error) {
		opts := muse.TurnOptionsFromContext(ctx)
		if err := opts.OnAccepted("original-ack"); err != nil {
			t.Fatal(err)
		}
		return nil, &muse.NoRetry{Err: errors.New("lost original response")}
	}
	failed := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "original-op", cid, 0, map[string]any{"model": "muse-image", "prompt": "new image"}), 409)
	turnID := failed["muse"].(map[string]any)["turn_id"].(string)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "different-op", cid, 1, map[string]any{"model": "muse-image", "prompt": "must not append"}), 409)
	if f.generateCalls.Load() != 1 {
		t.Fatal("unknown did not block next turn")
	}
	lookup := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/conversations/"+cid+"/operation", creativeOwnerA, "original-op", "", 0, nil), 200)
	if lookup["id"] != turnID {
		t.Fatal("lost HTTP acknowledgement not recoverable")
	}
	old := g.creativeState()
	old.close()
	g.creativeMu.Lock()
	g.creativeValue = nil
	g.creativeMu.Unlock()
	if err := g.initCreative(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.creativeState().close)
	f.generate = original
	recovery := &recoverableCreativeFake{fakeMediaClient: f, recover: func() ([]muse.Media, error) {
		name := "recovered.png"
		data := imageBytes(t)
		if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), data, 0600); err != nil {
			return nil, err
		}
		return []muse.Media{{Filename: name, Mime: "image/png", Kind: "image", Bytes: int64(len(data))}}, nil
	}}
	g.client = recovery
	creativeJSON(t, creativeRequest(g, "POST", "/v1/muse/turns/"+turnID+"/recover", creativeOwnerA, "", "", 0, nil), 202)
	deadline := time.Now().Add(3 * time.Second)
	for {
		out := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+turnID, creativeOwnerA, "", "", 0, nil), 200)
		if out["state"] == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recovery did not complete")
		}
		time.Sleep(time.Millisecond)
	}
	if recovery.recoverCalls.Load() != 1 || f.generateCalls.Load() != 1 || seen.calls.Load() != 0 {
		t.Fatal("recovery submitted new generation")
	}
}

func TestCreativeStoreSingleWriterAndRestartUnknown(t *testing.T) {
	root := t.TempDir()
	s, err := openCreativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := openCreativeStore(root); err == nil {
		second.close()
		t.Fatal("two writers accepted")
	}
	c, err := s.create("owner", "account", "client", "chat", "", "create", "fp-create")
	if err != nil {
		t.Fatal(err)
	}
	op, err := s.reserve("owner", c.ID, "account", "op", "fp-op", "/v1/images/generations", "image", 0, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.running("owner", op.ID, false); err != nil {
		t.Fatal(err)
	}
	s.close()
	s, err = openCreativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	restored := s.turn("owner", op.ID)
	if restored.State != "unknown" || s.conversation("owner", c.ID).Pending != op.ID {
		t.Fatal("restart cleared unknown fence")
	}
}

func TestCreativeProjectsSurviveAuthenticatedRestoreAndRejectWorkspaceChange(t *testing.T) {
	g, _, seen := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "create", "verified-principal")
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "first", cid, 0, map[string]any{"model": "muse-image", "prompt": "first"}), 200)
	oldSDKID := g.account.ID
	principal := g.creativeBindingID
	workspace := "fixture-workspace"
	g.resume = func(context.Context, *login.SessionSnapshot, login.ResumeOptions) (*login.Result, error) {
		return &login.Result{WorkspaceID: workspace, SessionStatus: "assigned", IdentityVerified: false, Cookies: map[string]string{"hatch_sess": "f000001"}, ValidationMethod: "session_endpoint"}, nil
	}
	restore := func() {
		t.Helper()
		if !g.startResume(&login.SessionSnapshot{Cookies: map[string]string{"hatch_sess": "synthetic-session"}}) {
			t.Fatal("restore was not started")
		}
		deadline := time.Now().Add(2 * time.Second)
		for g.currentState() != "ready" {
			if time.Now().After(deadline) {
				t.Fatal("restore did not complete")
			}
			time.Sleep(time.Millisecond)
		}
	}
	restore()
	if g.account.ID == oldSDKID || g.creativeBindingID != principal {
		t.Fatal("connection ID rotation changed the authenticated workspace binding")
	}
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "second", cid, 1, map[string]any{"model": "muse-image", "prompt": "second"}), 200)
	seen.mu.Lock()
	same := len(seen.sessions) == 2 && seen.sessions[0] == seen.sessions[1] && seen.previous[1] == "ack-1"
	seen.mu.Unlock()
	if !same {
		t.Fatal("session restore changed native SID or previous ACK")
	}
	workspace = "different-workspace"
	restore()
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "third", cid, 2, map[string]any{"model": "muse-image", "prompt": "must not append"}), 409)
	if seen.calls.Load() != 2 {
		t.Fatal("different upstream workspace received original project prompt")
	}
}

func TestCreativeRequiresAuthenticatedWorkspace(t *testing.T) {
	for _, result := range []*login.Result{nil, {}, {AccountID: "unverified"}, {IdentityVerified: true}, {WorkspaceID: "valid-but-unassigned"}, {SessionStatus: "assigned", WorkspaceID: "bad id"}} {
		if creativeWorkspaceBinding(result) != "" {
			t.Fatal("unverified principal was accepted")
		}
	}
	g, _, seen := newCreativeFixture(t)
	g.creativeBindingID = ""
	creativeJSON(t, creativeRequest(g, "POST", "/v1/muse/conversations", creativeOwnerA, "create", "", 0, map[string]any{"client_id": "test", "client_chat_id": "unverified", "mode": "native", "input_mode": "delta"}), 503)
	if seen.calls.Load() != 0 || len(g.creativeState().conversations(ownerHashForTest(creativeOwnerA))) != 0 {
		t.Fatal("unverified principal allocated native project")
	}
}

func TestCreativeActualLeaseWorkspaceMismatchIsKnownNotDispatched(t *testing.T) {
	g, f, seen := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "create", "lease-check")
	f.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
		if muse.TurnOptionsFromContext(ctx).ExpectedWorkspaceID != "fixture-workspace" {
			t.Fatal("fresh workspace was not passed to SDK")
		}
		return nil, muse.ErrWorkspaceChanged
	}
	response := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "op", cid, 0, map[string]any{"model": "muse-image", "prompt": "must not send"}), 503)
	if response["error"].(map[string]any)["code"] != "upstream_workspace_changed" || seen.calls.Load() != 0 {
		t.Fatal("lease mismatch was not preserved")
	}
	op := g.creativeState().operationByKey(ownerHashForTest(creativeOwnerA), cid, "op")
	if op.State != "failed" || op.MessageID != "" {
		t.Fatal("known zero-dispatch lease mismatch was left ambiguous")
	}
}
