package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

type creativePausedBody struct {
	io.Reader
	started, release chan struct{}
	first            bool
}

func (b *creativePausedBody) Read(p []byte) (int, error) {
	if !b.first {
		b.first = true
		close(b.started)
		<-b.release
	}
	return b.Reader.Read(p)
}
func (b *creativePausedBody) Close() error { return nil }

func TestCreativeReloadFailureKeepsInflightRequestFailClosed(t *testing.T) {
	g, _, seen := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "create", "reload")
	body := &creativePausedBody{Reader: bytes.NewBufferString(`{"model":"muse-image","prompt":"fixture"}`), started: make(chan struct{}), release: make(chan struct{})}
	r := httptest.NewRequest("POST", "http://"+listenAddress+"/v1/images/generations", body)
	r.RemoteAddr = "127.0.0.1:23456"
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Muse-Owner", creativeOwnerA)
	r.Header.Set("X-Muse-Conversation-Id", cid)
	r.Header.Set("X-Muse-Expected-Revision", "0")
	r.Header.Set("Idempotency-Key", "paused-operation")
	w := httptest.NewRecorder()
	done := make(chan any, 1)
	go func() { defer func() { done <- recover() }(); g.ServeHTTP(w, r) }()
	<-body.started
	store := g.creativeState()
	statePath := filepath.Join(store.root, "state.json")
	original, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.poisoned = true
	store.mu.Unlock()
	if err = os.WriteFile(statePath, []byte(`broken`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = g.initCreative(); err == nil {
		t.Fatal("invalid snapshot reopened")
	}
	if g.creativeState() == nil {
		t.Fatal("reload discarded stable fail-closed handle")
	}
	close(body.release)
	if caught := <-done; caught != nil {
		t.Fatalf("concurrent request panicked: %v", caught)
	}
	if w.Code != 503 || seen.calls.Load() != 0 {
		t.Fatalf("status=%d calls=%d", w.Code, seen.calls.Load())
	}
	if err = os.WriteFile(statePath, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err = g.initCreative(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.creativeState().close)
	creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/conversations/"+cid, creativeOwnerA, "", "", 0, nil), 200)
}

func TestCreativeAndLegacyVideoCannotRaceSameIdentity(t *testing.T) {
	for _, pausedBound := range []bool{true, false} {
		t.Run(map[bool]string{true: "bound-paused", false: "legacy-paused"}[pausedBound], func(t *testing.T) {
			g, f, _ := newCreativeFixture(t)
			cid := createCreativeProject(t, g, creativeOwnerA, "create", "cross-ledger")
			base := f.generate
			f.generate = func(ctx context.Context, req muse.GenRequest) ([]muse.Media, error) {
				if muse.TurnOptionsFromContext(ctx).SessionID == "" {
					return nil, errors.New("explicit fixture rejection")
				}
				return base(ctx, req)
			}
			started, release := make(chan struct{}), make(chan struct{})
			g.media.fetchImage = func(context.Context, string) ([]byte, string, error) {
				close(started)
				<-release
				return imageBytes(t), "image/png", nil
			}
			input := map[string]any{"model": "muse-video", "prompt": "paused", "input_reference": "https://fixture.example/ref.png"}
			pausedCID, pausedRev := "", int64(-1)
			if pausedBound {
				pausedCID, pausedRev = cid, 0
				input["model"] = "muse-image"
			}
			pausedPath := "/v1/videos"
			if pausedBound {
				pausedPath = "/v1/images/generations"
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- creativeRequest(g, "POST", pausedPath, creativeOwnerA, "shared-id", pausedCID, pausedRev, input)
			}()
			<-started
			if pausedBound {
				creativeJSON(t, creativeRequest(g, "POST", "/v1/videos", creativeOwnerA, "shared-id", "", -1, map[string]any{"model": "muse-video", "prompt": "legacy"}), 202)
			} else {
				creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "shared-id", cid, 0, map[string]any{"model": "muse-image", "prompt": "bound"}), 200)
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				g.mu.Lock()
				busy := g.busy
				g.mu.Unlock()
				if !busy {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("fixture did not settle")
				}
				time.Sleep(time.Millisecond)
			}
			close(release)
			response := <-done
			if response.Code != 409 || f.generateCalls.Load() != 1 {
				t.Fatalf("status=%d calls=%d body=%s", response.Code, f.generateCalls.Load(), response.Body.String())
			}
		})
	}
}

func TestCreativeRecoveryHonorsOriginalOutputLimit(t *testing.T) {
	for _, kind := range []string{"image", "video"} {
		t.Run(kind, func(t *testing.T) {
			g, f, _ := newCreativeFixture(t)
			cid := createCreativeProject(t, g, creativeOwnerA, "create", "output-limit")
			owner := ownerHashForTest(creativeOwnerA)
			endpoint, count := "/v1/images/generations", 2
			if kind == "video" {
				endpoint, count = "/v1/videos", 1
			}
			op, err := g.creativeState().reserve(owner, cid, g.creativeBindingFor(g.account), "op", "fixture", endpoint, kind, 0, nil, count)
			if err != nil {
				t.Fatal(err)
			}
			if err = g.creativeState().running(owner, op.ID, false); err != nil {
				t.Fatal(err)
			}
			if err = g.creativeState().accepted(owner, op.ID, "original-ack"); err != nil {
				t.Fatal(err)
			}
			if err = g.creativeState().finish(owner, op.ID, "unknown", "fixture", nil); err != nil {
				t.Fatal(err)
			}
			op = g.creativeState().turn(owner, op.ID)
			g.client = &recoverableCreativeFake{fakeMediaClient: f, recover: func() ([]muse.Media, error) {
				name, data, mime := "limit.png", imageBytes(t), "image/png"
				if kind == "video" {
					name, data, mime = "limit.mp4", videoBytes(), "video/mp4"
				}
				if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), data, 0600); err != nil {
					return nil, err
				}
				m := muse.Media{Filename: name, Mime: mime, Kind: kind, Bytes: int64(len(data))}
				return []muse.Media{m, m, m, m}, nil
			}}
			if _, err = g.acquireMedia(); err != nil {
				t.Fatal(err)
			}
			if err = g.creativeState().running(owner, op.ID, true); err != nil {
				t.Fatal(err)
			}
			g.runCreative(op, g.account, mediaInput{}, nil, true)
			out := g.creativeState().turn(owner, op.ID)
			if out.State != "completed" || len(out.OutputFiles) != count || f.generateCalls.Load() != 0 {
				t.Fatalf("state=%s outputs=%d calls=%d", out.State, len(out.OutputFiles), f.generateCalls.Load())
			}
		})
	}
}
