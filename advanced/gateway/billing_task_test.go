package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

func billingRequest(g *gateway, method, path, owner, task, key, cid string, body any) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "http://"+listenAddress+path, bytes.NewReader(raw))
	r.RemoteAddr = "127.0.0.1:32100"
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", "application/json")
	if owner != "" {
		r.Header.Set("X-Muse-Owner", owner)
	}
	if task != "" {
		r.Header.Set(billingTaskHeader, task)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if cid != "" {
		r.Header.Set("X-Muse-Conversation-Id", cid)
		r.Header.Set("X-Muse-Expected-Revision", "0")
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestBillingTaskRejectsForgedMalformedAndDuplicateHeader(t *testing.T) {
	for _, tc := range []struct {
		name, value                    string
		trusted, standalone, duplicate bool
	}{
		{name: "default is untrusted", value: strings.Repeat("a", 64)},
		{name: "standalone rejects forgery", value: strings.Repeat("a", 64), trusted: true, standalone: true},
		{name: "uppercase", value: strings.Repeat("A", 64), trusted: true},
		{name: "short", value: "abc", trusted: true},
		{name: "comma list", value: strings.Repeat("a", 64) + "," + strings.Repeat("b", 64), trusted: true},
		{name: "duplicates", value: strings.Repeat("a", 64), trusted: true, duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, client := mediaFixture(t)
			g.trustedRelayOwner = tc.trusted
			r := httptest.NewRequest("POST", "http://"+listenAddress+"/v1/videos", strings.NewReader(`{"model":"muse-video","prompt":"create a shape"}`))
			r.RemoteAddr = "127.0.0.1:32100"
			r.Header.Set("Authorization", "Bearer "+testKey)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(billingTaskHeader, tc.value)
			if tc.standalone {
				g.standaloneOwnerID = creativeOwnerA
			} else {
				r.Header.Set("X-Muse-Owner", creativeOwnerA)
			}
			if tc.duplicate {
				r.Header.Add(billingTaskHeader, tc.value)
			}
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			if w.Code != 400 || client.generateCalls.Load() != 0 || len(g.media.jobs) != 0 {
				t.Fatalf("untrusted task was accepted: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestBillingTaskPersistsBeforeDispatchAndAcrossMetadataRestart(t *testing.T) {
	for _, mode := range []string{"native_image", "native_video", "legacy_image", "legacy_video"} {
		t.Run(mode, func(t *testing.T) {
			g, client, _ := newCreativeFixture(t)
			g.trustedRelayOwner = true
			task, changed := strings.Repeat("c", 64), strings.Repeat("d", 64)
			cid, path, model := "", "/v1/images/generations", "muse-image"
			native, video := strings.HasPrefix(mode, "native"), strings.HasSuffix(mode, "video")
			if native {
				cid = createCreativeProject(t, g, creativeOwnerA, "create-billing-project", mode)
			}
			if video {
				path, model = "/v1/videos", "muse-video"
			}
			original := client.generate
			if !native {
				// The generic fixture has no native ACK callback.
				client.generate = func(_ context.Context, request muse.GenRequest) ([]muse.Media, error) {
					name, mime, raw := "billing.png", "image/png", imageBytes(t)
					if request.Kind == "video" {
						name, mime, raw = "billing.mp4", "video/mp4", mp4MetadataFixture(640, 360, 3.25)
					}
					if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), raw, 0600); err != nil {
						return nil, err
					}
					return []muse.Media{{Filename: name, Mime: mime, Kind: request.Kind}}, nil
				}
				original = client.generate
			}
			client.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
				var persisted []byte
				var err error
				if native {
					persisted, err = os.ReadFile(filepath.Join(g.creativeState().root, "state.json"))
				} else {
					dir := g.media.imageTasksDir
					if video {
						dir = g.media.tasksDir
					}
					entries, readErr := os.ReadDir(dir)
					if readErr != nil || len(entries) != 1 {
						return nil, errors.New("intent missing before dispatch")
					}
					persisted, err = os.ReadFile(filepath.Join(dir, entries[0].Name()))
				}
				if err != nil || !bytes.Contains(persisted, []byte(`"billing_task_id":"`+task+`"`)) {
					return nil, errors.New("billing task not durable before dispatch")
				}
				return original(ctx, request)
			}
			body := map[string]any{"model": model, "prompt": "create a geometric shape"}
			created := billingRequest(g, "POST", path, creativeOwnerA, task, "billing-op", cid, body)
			if created.Code != 200 && created.Code != 202 {
				t.Fatalf("creation failed: %d %s", created.Code, created.Body.String())
			}
			lookup := "/v1/muse/billing-tasks/" + task
			deadline := time.Now().Add(3 * time.Second)
			var taskObject map[string]any
			for {
				taskObject = creativeJSON(t, billingRequest(g, "GET", lookup, creativeOwnerA, "", "", "", nil), 200)
				if taskObject["state"] == "completed" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("billing task not completed: %v", taskObject)
				}
				time.Sleep(time.Millisecond)
			}
			if taskObject["billing_task_id"] != task {
				t.Fatal("billing lookup lost association")
			}
			result := taskObject
			if native || !video {
				result = taskObject["result"].(map[string]any)
			}
			if result["billing_task_id"] != task {
				t.Fatal("result lost association")
			}
			fileID, _ := result["file_id"].(string)
			if !video {
				fileID = result["data"].([]any)[0].(map[string]any)["file_id"].(string)
			}
			metadata := creativeJSON(t, billingRequest(g, "GET", "/v1/files/"+fileID, creativeOwnerA, "", "", "", nil), 200)
			if metadata["billing_task_id"] != task {
				t.Fatal("generated file lost association")
			}
			binary := billingRequest(g, "GET", "/v1/files/"+fileID+"/content", creativeOwnerA, "", "", "", nil)
			if binary.Code != 200 || binary.Header().Get(billingTaskHeader) != task {
				t.Fatal("binary lost association")
			}
			creativeJSON(t, billingRequest(g, "GET", lookup, creativeOwnerB, "", "", "", nil), 404)
			creativeJSON(t, billingRequest(g, "GET", "/v1/files/"+fileID, creativeOwnerB, "", "", "", nil), 404)
			creativeJSON(t, billingRequest(g, "GET", "/v1/files/"+fileID, creativeOwnerA, changed, "", "", nil), 409)
			creativeJSON(t, billingRequest(g, "POST", path, creativeOwnerA, changed, "billing-op", cid, body), 409)
			creativeJSON(t, billingRequest(g, "POST", path, creativeOwnerA, "", "billing-op", cid, body), 409)
			if err := g.enableMedia(g.media.root); err != nil {
				t.Fatal(err)
			}
			g.creativeState().close()
			g.creativeMu.Lock()
			g.creativeValue = nil
			g.creativeMu.Unlock()
			if err := g.initCreative(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(g.creativeState().close)
			restored := creativeJSON(t, billingRequest(g, "GET", lookup, creativeOwnerA, "", "", "", nil), 200)
			if restored["state"] != "completed" || restored["billing_task_id"] != task || client.generateCalls.Load() != 1 {
				t.Fatal("restart lost or replayed billing task")
			}
		})
	}
}

func TestBillingTaskImageIntentFailureDoesNotDispatch(t *testing.T) {
	g, client := mediaFixture(t)
	g.trustedRelayOwner = true
	g.media.imageTasksDir = filepath.Join(t.TempDir(), "missing", "tasks")
	w := billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, strings.Repeat("c", 64), "image-op", "", map[string]any{"model": "muse-image", "prompt": "create a shape"})
	if w.Code != 500 || client.generateCalls.Load() != 0 {
		t.Fatalf("failed intent dispatched: %d %s", w.Code, w.Body.String())
	}
}

func TestBillingTaskUnknownImageSurvivesRestartWithoutReplay(t *testing.T) {
	g, client := mediaFixture(t)
	g.trustedRelayOwner = true
	client.generate = func(context.Context, muse.GenRequest) ([]muse.Media, error) {
		return nil, &muse.NoRetry{Err: errors.New("synthetic uncertain result")}
	}
	task := strings.Repeat("c", 64)
	body := map[string]any{"model": "muse-image", "prompt": "create a shape"}
	creativeJSON(t, billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, task, "uncertain-image", "", body), 409)
	if err := g.enableMedia(g.media.root); err != nil {
		t.Fatal(err)
	}
	out := creativeJSON(t, billingRequest(g, "GET", "/v1/muse/billing-tasks/"+task, creativeOwnerA, "", "", "", nil), 200)
	if out["state"] != "unknown" || out["billing_task_id"] != task {
		t.Fatal("unknown task lost its durable billing association")
	}
	creativeJSON(t, billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, task, "uncertain-image", "", body), 409)
	if client.generateCalls.Load() != 1 {
		t.Fatal("unknown task was replayed")
	}
}

func TestBillingTaskNativeRecoveryKeepsOriginalAssociation(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	g.trustedRelayOwner = true
	client.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
		if err := muse.TurnOptionsFromContext(ctx).OnAccepted("billing-original-ack"); err != nil {
			return nil, err
		}
		return nil, &muse.NoRetry{Err: errors.New("synthetic uncertain result")}
	}
	task := strings.Repeat("c", 64)
	cid := createCreativeProject(t, g, creativeOwnerA, "create-recovery", "billing-recovery")
	creativeJSON(t, billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, task, "original-image", cid, map[string]any{"model": "muse-image", "prompt": "create a shape"}), 409)
	lookup := "/v1/muse/billing-tasks/" + task
	unknown := creativeJSON(t, billingRequest(g, "GET", lookup, creativeOwnerA, "", "", "", nil), 200)
	if unknown["state"] != "unknown" {
		t.Fatal("original task was not retained")
	}
	recovery := &recoverableCreativeFake{fakeMediaClient: client, recover: func() ([]muse.Media, error) {
		name := "billing-recovered.png"
		if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), imageBytes(t), 0600); err != nil {
			return nil, err
		}
		return []muse.Media{{Filename: name, Mime: "image/png", Kind: "image"}}, nil
	}}
	g.client = recovery
	path := "/v1/muse/turns/" + unknown["id"].(string) + "/recover"
	creativeJSON(t, billingRequest(g, "POST", path, creativeOwnerA, strings.Repeat("d", 64), "", "", nil), 409)
	creativeJSON(t, billingRequest(g, "POST", path, creativeOwnerA, "", "", "", nil), 202)
	deadline := time.Now().Add(3 * time.Second)
	var completed map[string]any
	for {
		completed = creativeJSON(t, billingRequest(g, "GET", lookup, creativeOwnerA, "", "", "", nil), 200)
		if completed["state"] == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original task was not recovered")
		}
		time.Sleep(time.Millisecond)
	}
	fileID := completed["result"].(map[string]any)["data"].([]any)[0].(map[string]any)["file_id"].(string)
	file := creativeJSON(t, billingRequest(g, "GET", "/v1/files/"+fileID, creativeOwnerA, "", "", "", nil), 200)
	if file["billing_task_id"] != task || completed["billing_task_id"] != task || client.generateCalls.Load() != 1 || recovery.recoverCalls.Load() != 1 {
		t.Fatal("recovery changed the billing association or regenerated")
	}
}

func TestBillingTaskNativeAndVideoIntentFailureDoesNotDispatch(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy video", true: "native image"}[native], func(t *testing.T) {
			g, client, _ := newCreativeFixture(t)
			g.trustedRelayOwner = true
			cid, path, model := "", "/v1/videos", "muse-video"
			if native {
				cid = createCreativeProject(t, g, creativeOwnerA, "create-failure", "billing-failure")
				path, model = "/v1/images/generations", "muse-image"
				g.creativeState().persistFault = func(stage string) error {
					if stage == "before_write" {
						return errors.New("synthetic intent failure")
					}
					return nil
				}
			} else {
				g.media.tasksDir = filepath.Join(t.TempDir(), "missing", "tasks")
			}
			w := billingRequest(g, "POST", path, creativeOwnerA, strings.Repeat("c", 64), "failing-op", cid, map[string]any{"model": model, "prompt": "create a shape"})
			if w.Code < 500 || client.generateCalls.Load() != 0 {
				t.Fatalf("failed intent dispatched: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestBillingTaskNoHeaderFingerprintAndLegacyResourceStayUnassociated(t *testing.T) {
	if billingFingerprint("old-fixture-digest", "") != "old-fixture-digest" {
		t.Fatal("legacy fingerprint changed")
	}
	g, _ := mediaFixture(t)
	g.trustedRelayOwner = true
	name := "old.png"
	if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), imageBytes(t), 0600); err != nil {
		t.Fatal(err)
	}
	record, err := g.media.registerOutput(ownerHashForTest(creativeOwnerA), muse.Media{Filename: name, Mime: "image/png", Kind: "image"})
	if err != nil {
		t.Fatal(err)
	}
	out := creativeJSON(t, billingRequest(g, "GET", "/v1/files/"+record.ID, creativeOwnerA, "", "", "", nil), 200)
	if _, ok := out["billing_task_id"]; ok {
		t.Fatal("old file was retroactively billed")
	}
	creativeJSON(t, billingRequest(g, "GET", "/v1/files/"+record.ID, creativeOwnerA, strings.Repeat("c", 64), "", "", nil), 409)
	creativeJSON(t, billingRequest(g, "GET", "/v1/muse/billing-tasks/"+strings.Repeat("c", 64), creativeOwnerA, "", "", "", nil), 404)
}

func TestBillingTaskNotDispatchedReceiptOnlyForConfirmedCreationRejection(t *testing.T) {
	for _, mode := range []string{"invalid legacy input", "stale native revision", "busy before reservation"} {
		t.Run(mode, func(t *testing.T) {
			g, client, _ := newCreativeFixture(t)
			g.trustedRelayOwner = true
			task := strings.Repeat("c", 64)
			cid, path := "", "/v1/videos"
			body := map[string]any{"model": "wrong-model", "prompt": "create a shape"}
			before := client.generateCalls.Load()
			if mode != "invalid legacy input" {
				cid = createCreativeProject(t, g, creativeOwnerA, "create-rejection", strings.ReplaceAll(mode, " ", "-"))
				path = "/v1/images/generations"
				body["model"] = "muse-image"
				if mode == "stale native revision" {
					creativeJSON(t, billingRequest(g, "POST", path, creativeOwnerA, "", "prior-operation", cid, body), 200)
					before = client.generateCalls.Load()
				} else {
					g.mu.Lock()
					g.busy = true
					g.mu.Unlock()
				}
			}
			w := billingRequest(g, "POST", path, creativeOwnerA, task, "rejected-operation", cid, body)
			if w.Code < 400 || w.Code >= 500 || w.Header().Get(dispatchStateHeader) != "not_dispatched" || w.Header().Get(billingTaskHeader) != task || client.generateCalls.Load() != before {
				t.Fatalf("rejection did not prove original intent absent: %d %v %s", w.Code, w.Header(), w.Body.String())
			}
			if err := g.enableMedia(g.media.root); err != nil {
				t.Fatal(err)
			}
			receipt := creativeJSON(t, billingRequest(g, "GET", "/v1/muse/billing-tasks/"+task, creativeOwnerA, "", "", "", nil), 200)
			if receipt["state"] != "failed" || receipt["dispatch_state"] != "not_dispatched" || receipt["billing_task_id"] != task {
				t.Fatal("rejected intent could not be recovered after restart")
			}
			creativeJSON(t, billingRequest(g, "GET", "/v1/muse/billing-tasks/"+task, creativeOwnerB, "", "", "", nil), 404)
			// Even a corrected payload may not dispatch the same terminal ID.
			replay := billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, task, "corrected-operation", "", map[string]any{"model": "muse-image", "prompt": "create a shape"})
			if replay.Code != 409 || replay.Header().Get(dispatchStateHeader) != "not_dispatched" || client.generateCalls.Load() != before {
				t.Fatal("a durable rejected intent was dispatched later")
			}
		})
	}
}

func TestBillingTaskNotDispatchedReceiptNeverCoversUnknownOrServerFailure(t *testing.T) {
	for _, mode := range []string{"unknown original", "intent persistence failed"} {
		t.Run(mode, func(t *testing.T) {
			g, client := mediaFixture(t)
			g.trustedRelayOwner = true
			task := strings.Repeat("c", 64)
			body := map[string]any{"model": "muse-image", "prompt": "create a shape"}
			if mode == "intent persistence failed" {
				g.media.imageTasksDir = filepath.Join(t.TempDir(), "missing", "tasks")
			} else {
				client.generate = func(context.Context, muse.GenRequest) ([]muse.Media, error) {
					return nil, &muse.NoRetry{Err: errors.New("synthetic uncertain result")}
				}
			}
			for i := 0; i < 2; i++ {
				w := billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, task, "original-operation", "", body)
				if w.Code < 400 || w.Header().Get(dispatchStateHeader) != "" {
					t.Fatalf("uncertain outcome acquired a not-dispatched receipt: %d %v", w.Code, w.Header())
				}
			}
			want := int32(0)
			if mode == "unknown original" {
				want = 1
			}
			if client.generateCalls.Load() != want {
				t.Fatal("original operation was replayed")
			}
		})
	}
}

func TestBillingTaskConcurrentOriginalCannotClaimNotDispatched(t *testing.T) {
	g, client := mediaFixture(t)
	g.trustedRelayOwner = true
	started, release := make(chan struct{}), make(chan struct{})
	original := client.generate
	client.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return original(ctx, request)
	}
	task := strings.Repeat("c", 64)
	body := map[string]any{"model": "muse-image", "prompt": "create a shape"}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, task, "concurrent-operation", "", body)
	}()
	<-started
	w := billingRequest(g, "POST", "/v1/images/generations", creativeOwnerA, task, "concurrent-operation", "", body)
	close(release)
	first := <-done
	if w.Code != 409 || w.Header().Get(dispatchStateHeader) != "" || first.Code != 200 || client.generateCalls.Load() != 1 {
		t.Fatalf("concurrent delivery could release or replay original: duplicate=%d first=%d", w.Code, first.Code)
	}
}

func TestBillingTaskReceiptPersistenceFailureNeverClaimsProof(t *testing.T) {
	g, client := mediaFixture(t)
	g.trustedRelayOwner = true
	g.media.billingReceiptsDir = filepath.Join(t.TempDir(), "missing", "receipts")
	task := strings.Repeat("c", 64)
	w := billingRequest(g, "POST", "/v1/videos", creativeOwnerA, task, "rejected-operation", "", map[string]any{"model": "wrong-model", "prompt": "create a shape"})
	if w.Code != 400 || w.Header().Get(dispatchStateHeader) != "" || client.generateCalls.Load() != 0 {
		t.Fatal("failed durable rejection invented a proof")
	}
	creativeJSON(t, billingRequest(g, "GET", "/v1/muse/billing-tasks/"+task, creativeOwnerA, "", "", "", nil), 404)
}
