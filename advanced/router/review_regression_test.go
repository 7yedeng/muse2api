package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func taskCall(rt *router, method, path, owner, key, cid, task, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+entryKey)
	r.Header.Set("X-Muse-Owner", owner)
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if task != "" {
		r.Header.Set("X-Muse-Billing-Task", task)
	}
	if cid != "" {
		r.Header.Set("X-Muse-Conversation-Id", cid)
		r.Header.Set("X-Muse-Expected-Revision", "0")
	}
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	return w
}

func TestBillingHeaderSurvivesJSONCacheRestartSSEAndBinary(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "billing-project")
	task := strings.Repeat("d", 64)
	body := `{"prompt":"synthetic"}`
	w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, body)
	image := object(t, w, 202)
	turn := image["id"].(string)
	file := image["result"].(map[string]any)["data"].([]any)[0].(map[string]any)["file_id"].(string)
	if w.Header().Get("X-Muse-Billing-Task") != task {
		t.Fatal("JSON lost billing header")
	}
	for _, id := range []string{turn, file} {
		if x.rt.store.data.Resources[id].Context["X-Muse-Billing-Task"] != task {
			t.Fatal("resource context lost billing association")
		}
	}
	w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, body)
	assertStatus(t, w, 202)
	if w.Header().Get("X-Muse-Billing-Task") != task || totalMedia(x) != 1 {
		t.Fatal("cached receipt lost billing header or replayed")
	}
	x.rt.close()
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/muse/turns/" + turn, "/v1/files/" + file, "/v1/files/" + file + "/content"} {
		w = taskCall(x.rt, "GET", path, ownerA, "", "", task, "")
		assertStatus(t, w, 200)
		if w.Header().Get("X-Muse-Billing-Task") != task {
			t.Fatalf("%s lost billing header", path)
		}
	}
	w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, body)
	assertStatus(t, w, 202)
	if w.Header().Get("X-Muse-Billing-Task") != task || totalMedia(x) != 1 {
		t.Fatal("restart lost cached billing header")
	}
	streamTask := strings.Repeat("e", 64)
	w = taskCall(x.rt, "POST", "/v1/chat/completions", ownerA, streamTask, "", streamTask, `{"model":"muse-default","messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
	assertStatus(t, w, 200)
	if w.Header().Get("X-Muse-Billing-Task") != streamTask || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal("SSE lost billing header or stream")
	}
}

func TestMalformedBillingResponseHeadersFailBeforeDelivery(t *testing.T) {
	for _, kind := range []string{"json", "sse", "binary"} {
		for _, bad := range []string{"empty", "invalid", "duplicate"} {
			t.Run(kind+"/"+bad, func(t *testing.T) {
				x := newFixture(t)
				file := object(t, upload(t, x.rt, ownerA, "file", "", "boundary", "bytes"), 200)["id"].(string)
				for _, f := range []*fakeGateway{x.a, x.b} {
					f.mu.Lock()
					f.hook = func(w http.ResponseWriter, r *http.Request) bool {
						if r.Method != "POST" && !strings.HasSuffix(r.URL.Path, "/content") {
							return false
						}
						value := strings.Repeat("f", 64)
						if bad == "empty" {
							value = ""
						}
						if bad == "invalid" {
							value = "private-invalid-task"
						}
						w.Header().Set("X-Muse-Billing-Task", value)
						if bad == "duplicate" {
							w.Header().Add("X-Muse-Billing-Task", strings.Repeat("a", 64))
						}
						switch kind {
						case "json":
							sendJSON(w, 202, map[string]any{"id": "file-undeliverable"})
						case "sse":
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = io.WriteString(w, "data: {\"id\":\"file-undeliverable\"}\n\ndata: [DONE]\n\n")
						case "binary":
							w.Header().Set("Content-Type", "video/mp4")
							_, _ = io.WriteString(w, "private-binary")
						}
						return true
					}
					f.mu.Unlock()
				}
				var w *httptest.ResponseRecorder
				if kind == "binary" {
					w = jsonCall(x.rt, "GET", "/v1/files/"+file+"/content", ownerA, "", "", "")
				} else {
					w = jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "bad-header", "", `{"prompt":"synthetic"}`)
				}
				assertStatus(t, w, 502)
				if w.Header().Get("X-Muse-Billing-Task") != "" || strings.Contains(w.Body.String(), "private-") || strings.Contains(w.Body.String(), "file-undeliverable") {
					t.Fatal("invalid header/body crossed delivery boundary")
				}
			})
		}
	}
}

func TestBusinessHeaderTimeoutAllowsDelayedSynchronousResponse(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "delayed-project")
	production := x.rt.client.Transport.(*http.Transport)
	if production.ResponseHeaderTimeout < 12*time.Minute || production.ResponseHeaderTimeout >= 20*time.Minute {
		t.Fatal("business timeout does not cover legitimate synchronous processing")
	}
	f := x.a
	if x.rt.store.data.Resources[p].Slot == "b" {
		f = x.b
	}
	f.mu.Lock()
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/images/generations" {
			time.Sleep(60 * time.Millisecond)
		}
		return false
	}
	f.mu.Unlock()
	x.rt.client.CloseIdleConnections()
	x.rt.client = secureClientWithHeaderTimeout(10 * time.Millisecond)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "too-short", p, `{"prompt":"synthetic"}`), 502)
	// Scale the business window down for this fake; the real configuration is
	// checked above. No test waits ninety seconds or twelve minutes.
	x.rt.client.CloseIdleConnections()
	x.rt.client = secureClientWithHeaderTimeout(500 * time.Millisecond)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "long-enough", p, `{"prompt":"synthetic"}`), 202)
	if totalMedia(x) != 2 {
		t.Fatal("timeout test unexpectedly replayed a creation")
	}
}

func TestLegacyFirstContentReadPinsPathAndDefaultAcrossRestart(t *testing.T) {
	x := newFixture(t)
	x.rt.close()
	x.cfg.LegacyDefaultSlot = "a"
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := "file-legacy-content-first"
	task := strings.Repeat("f", 64)
	x.a.mu.Lock()
	x.a.resources[file] = map[string]any{"id": file, "object": "file"}
	x.a.owners[file] = ownerA
	x.a.billing[file] = task
	x.a.mu.Unlock()
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+file+"/content", ownerB, "", "", ""), 404)
	if _, exists := x.rt.store.data.Resources[file]; exists {
		t.Fatal("failed owner check registered legacy file")
	}
	w := jsonCall(x.rt, "GET", "/v1/files/"+file+"/content", ownerA, "", "", "")
	assertStatus(t, w, 200)
	if w.Body.String() != "fake-binary-content" || x.rt.store.data.Resources[file].Slot != "a" || x.rt.store.data.Resources[file].Context["X-Muse-Billing-Task"] != task {
		t.Fatal("legacy first content not persistently bound")
	}
	x.rt.close()
	x.cfg.LegacyDefaultSlot = ""
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+file+"/content", ownerA, "", "", ""), 200)
	x.rt.close()
	changed := x.cfg
	changed.LegacyDefaultSlot = "b"
	if rt, err := newRouter(changed); err == nil {
		rt.close()
		t.Fatal("legacy default migrated to another account")
	}
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
}

func TestUnusedLegacyDefaultAlsoPinnedAndFirstContentWriteFailure(t *testing.T) {
	x := newFixture(t)
	x.rt.close()
	x.cfg.LegacyDefaultSlot = "a"
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	x.rt.close()
	changed := x.cfg
	changed.LegacyDefaultSlot = "b"
	if rt, err := newRouter(changed); err == nil {
		rt.close()
		t.Fatal("unused legacy default changed account")
	}
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := "file-legacy-write-failure"
	x.a.mu.Lock()
	x.a.resources[file] = map[string]any{"id": file}
	x.a.owners[file] = ownerA
	x.a.mu.Unlock()
	x.rt.store.write = func(string, []byte) error { return errState }
	w := jsonCall(x.rt, "GET", "/v1/files/"+file+"/content", ownerA, "", "", "")
	assertStatus(t, w, 503)
	if strings.Contains(w.Body.String(), "fake-binary") {
		t.Fatal("unpersisted legacy content delivered")
	}
}

func referenceMultipart(t *testing.T, rt *router, cid, boundary string, reverse bool) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.SetBoundary(boundary)
	_ = form.WriteField("prompt", "synthetic preserve first reference subject")
	parts := []struct{ name, filename, content string }{{"image", "first.png", "synthetic-first-image"}, {"image[]", "second.png", "synthetic-second-image"}}
	if reverse {
		parts[0], parts[1] = parts[1], parts[0]
	}
	for _, p := range parts {
		part, err := form.CreateFormFile(p.name, p.filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(part, p.content)
	}
	_ = form.Close()
	return call(rt, "POST", "/v1/images/edits", ownerA, "ordered-references", cid, form.FormDataContentType(), body.Bytes())
}

func TestMultipartReferenceAliasWireOrderParticipatesInFingerprint(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "ordered")
	first := referenceMultipart(t, x.rt, p, "boundary-first", false)
	assertStatus(t, first, 202)
	second := referenceMultipart(t, x.rt, p, "boundary-second", false)
	assertStatus(t, second, 202)
	if first.Body.String() != second.Body.String() || totalMedia(x) != 1 {
		t.Fatal("boundary changed equivalent multipart identity")
	}
	assertStatus(t, referenceMultipart(t, x.rt, p, "boundary-third", true), 409)
	if totalMedia(x) != 1 {
		t.Fatal("reference alias reorder dispatched")
	}
}

func TestAllAttachmentReferenceFormsStayInOwnerSlot(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "attachment-a")
	q := project(t, x.rt, ownerA, "attachment-b")
	a := object(t, upload(t, x.rt, ownerA, "a-upload", p, "boundary-a", "bytes"), 200)["id"].(string)
	b := object(t, upload(t, x.rt, ownerA, "b-upload", q, "boundary-b", "bytes"), 200)["id"].(string)
	shapes := []struct {
		name string
		part func(string) any
	}{
		{"file-url", func(id string) any { return map[string]any{"type": "file", "file": map[string]string{"file_url": id}} }},
		{"file-data", func(id string) any {
			return map[string]any{"type": "file", "file": map[string]string{"file_data": id, "filename": "fixture.pdf"}}
		}},
		{"video-string", func(id string) any { return map[string]any{"type": "video_url", "video_url": id} }},
		{"video-object", func(id string) any {
			return map[string]any{"type": "video_url", "video_url": map[string]string{"url": id}}
		}},
		{"audio-file", func(id string) any {
			return map[string]any{"type": "input_audio", "input_audio": map[string]string{"file_id": id, "format": "mp3"}}
		}},
		{"audio-url", func(id string) any {
			return map[string]any{"type": "input_audio", "input_audio": map[string]string{"url": id, "format": "mp3"}}
		}},
		{"audio-data", func(id string) any {
			return map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": id, "format": "mp3"}}
		}},
	}
	chat := func(parts ...any) string {
		content := []any{map[string]string{"type": "text", "text": "synthetic describe attachments"}}
		content = append(content, parts...)
		raw, _ := json.Marshal(map[string]any{"model": "muse-default", "stream": true, "messages": []any{map[string]any{"role": "user", "content": content}}})
		return string(raw)
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			before := totalMedia(x)
			key := "same-slot-" + shape.name
			w := jsonCall(x.rt, "POST", "/v1/chat/completions", ownerA, key, "", chat(shape.part(a)))
			assertStatus(t, w, 200)
			if x.rt.store.data.Intents[digest(ownerA+"\x00"+key)].Slot != x.rt.store.data.Resources[a].Slot {
				t.Fatal("unbound chat reference sent to another slot")
			}
			assertStatus(t, jsonCall(x.rt, "POST", "/v1/chat/completions", ownerA, "cross-slot-"+shape.name, "", chat(shape.part(a), shape.part(b))), 409)
			assertStatus(t, jsonCall(x.rt, "POST", "/v1/chat/completions", ownerB, "cross-owner-"+shape.name, "", chat(shape.part(a))), 404)
			if totalMedia(x) != before+1 {
				t.Fatal("rejected attachment dispatched")
			}
		})
	}
}

func TestClientConflictsDoNotCoolSlotButSharedBusyDoes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		cool   bool
	}{{"revision_conflict", 409, false}, {"creative_operation_pending", 409, false}, {"idempotency_conflict", 409, false}, {"gateway_busy", 429, true}, {"upstream_quota_exhausted", 429, true}, {"upstream_auth_required", 503, true}} {
		t.Run(tc.name, func(t *testing.T) {
			x := newFixture(t)
			p := project(t, x.rt, ownerA, "p")
			_ = project(t, x.rt, ownerA, "q")
			bound := x.rt.store.data.Resources[p].Slot
			f := x.a
			if bound == "b" {
				f = x.b
			}
			f.mu.Lock()
			f.hook = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v1/images/generations" {
					sendJSON(w, tc.status, map[string]any{"error": map[string]string{"code": tc.name}})
					return true
				}
				return false
			}
			f.mu.Unlock()
			assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "conflict", p, `{"prompt":"synthetic"}`), tc.status)
			x.rt.mu.Lock()
			cooled := time.Now().Before(x.rt.byID[bound].blockedUntil)
			for i, sl := range x.rt.slots {
				if sl.id == bound {
					x.rt.cursor = i
				}
			}
			x.rt.mu.Unlock()
			if cooled != tc.cool {
				t.Fatalf("slot cooldown=%v want=%v", cooled, tc.cool)
			}
			fresh := project(t, x.rt, ownerB, "unrelated")
			if (x.rt.store.data.Resources[fresh].Slot == bound) == tc.cool {
				t.Fatal("unrelated owner's new assignment ignored conflict scope")
			}
		})
	}
}
