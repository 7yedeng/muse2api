package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const ownerA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const ownerB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const entryKey = "router-entry-key-at-least-24-characters"
const slotKey = "slot-api-key-at-least-24-characters"

type fakeGateway struct {
	mu          sync.Mutex
	name        string
	server      *httptest.Server
	count       int
	creates     int
	media       int
	resources   map[string]map[string]any
	owners      map[string]string
	projects    map[string]map[string]any
	ops         map[string]map[string]any
	billing     map[string]string
	hook        func(http.ResponseWriter, *http.Request) bool
	leakList    bool
	unavailable bool
}

func newFake(t *testing.T, name string) *fakeGateway {
	f := &fakeGateway{name: name, resources: map[string]map[string]any{}, owners: map[string]string{}, projects: map[string]map[string]any{}, ops: map[string]map[string]any{}, billing: map[string]string{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}
func (f *fakeGateway) next(prefix string) string {
	f.count++
	return fmt.Sprintf("%s%048x", prefix, uint64(f.name[0])<<32|uint64(f.count))
}
func (f *fakeGateway) totals() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, f.media
}
func (f *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+slotKey {
		http.Error(w, "private credential rejected", 401)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/health" {
		if f.unavailable {
			sendJSON(w, 200, map[string]string{"status": "ok", "upstream": "authentication_required"})
			return
		}
		sendJSON(w, 200, map[string]string{"status": "ok", "upstream": "ready"})
		return
	}
	if f.hook != nil && f.hook(w, r) {
		return
	}
	owner := r.Header.Get("X-Muse-Owner")
	if strings.HasPrefix(r.URL.Path, "/v1/muse/billing-tasks/") {
		task := strings.TrimPrefix(r.URL.Path, "/v1/muse/billing-tasks/")
		result := f.ops[owner+"\x00"+task]
		if result == nil {
			http.Error(w, "private task not found", 404)
			return
		}
		w.Header().Set("X-Muse-Billing-Task", task)
		if result["dispatch_state"] == "not_dispatched" {
			w.Header().Set("X-Muse-Dispatch-State", "not_dispatched")
		}
		sendJSON(w, 200, result)
		return
	}
	if r.URL.Path == "/v1/muse/capabilities" {
		sendJSON(w, 200, map[string]any{"object": "muse.capabilities", "native_conversations": true, "async_images": f.name == "a", "protocol_version": "1"})
		return
	}
	if r.URL.Path == "/v1/models" {
		sendJSON(w, 200, map[string]any{"object": "list", "data": []any{map[string]any{"id": "muse-image"}, map[string]any{"id": "slot-" + f.name}}})
		return
	}
	if r.URL.Path == "/v1/muse/conversations" {
		if r.Method == "GET" {
			data := []any{}
			for id, p := range f.projects {
				if f.leakList || f.owners[id] == owner {
					data = append(data, p)
				}
			}
			sendJSON(w, 200, map[string]any{"object": "list", "data": data})
			return
		}
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		id := f.next("mcv-")
		p["id"] = id
		p["object"] = "muse.conversation"
		p["revision"] = 0
		f.projects[id] = p
		f.resources[id] = p
		f.owners[id] = owner
		f.creates++
		if r.Header.Get("Idempotency-Key") == "lost-project" {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		sendJSON(w, 201, p)
		return
	}
	id := resourceInPath(r.URL.Path)
	if id != "" {
		if f.owners[id] != owner {
			http.Error(w, "private upstream not found", 404)
			return
		}
		if task := f.billing[id]; task != "" {
			w.Header().Set("X-Muse-Billing-Task", task)
		}
		if strings.HasSuffix(r.URL.Path, "/operation") {
			result := f.ops[owner+"\x00"+r.Header.Get("Idempotency-Key")]
			if result == nil {
				http.Error(w, "not found", 404)
				return
			}
			sendJSON(w, 200, result)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/content") {
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("fake-binary-content"))
			return
		}
		sendJSON(w, 200, f.resources[id])
		return
	}
	if r.Method != "POST" {
		http.Error(w, "unsupported", 404)
		return
	}
	f.creates++
	if r.URL.Path == "/v1/files" {
		file := f.next("file-")
		p := map[string]any{"id": file, "object": "file"}
		f.resources[file] = p
		f.owners[file] = owner
		sendJSON(w, 200, p)
		return
	}
	f.media++
	key := r.Header.Get("Idempotency-Key")
	if key == "transport-unknown" {
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
		return
	}
	cid := r.Header.Get("X-Muse-Conversation-Id")
	turn := f.next("mtu-")
	file := f.next("file-")
	meta := map[string]any{"conversation_id": cid, "turn_id": turn, "revision": 1, "confirmed_revision": 0, "state": "unknown"}
	p := map[string]any{"id": turn, "object": "muse.turn", "muse": meta, "state": "unknown", "result": map[string]any{"data": []any{map[string]any{"file_id": file, "url": "/v1/files/" + file + "/content"}}}}
	if r.URL.Path == "/v1/videos" {
		video := f.next("video-")
		p["resource_id"] = video
		p["result"] = map[string]any{"id": video, "file_id": file, "object": "video"}
		f.resources[video] = p
		f.owners[video] = owner
	}
	f.resources[turn] = p
	f.owners[turn] = owner
	f.resources[file] = map[string]any{"id": file, "object": "file"}
	f.owners[file] = owner
	f.ops[owner+"\x00"+key] = p
	if task := r.Header.Get("X-Muse-Billing-Task"); task != "" {
		w.Header().Set("X-Muse-Billing-Task", task)
		p["billing_task_id"] = task
		for _, id := range []string{turn, file} {
			f.billing[id] = task
		}
		if video, ok := p["resource_id"].(string); ok {
			f.billing[video] = task
		}
	}
	if key == strings.Repeat("c", 64) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
		return
	}
	if cid != "" {
		w.Header().Set("X-Muse-Conversation-Id", cid)
	}
	w.Header().Set("X-Muse-Turn-Id", turn)
	if r.URL.Path == "/v1/chat/completions" {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"%s\"}\n\ndata: [DONE]\n\n", file)
		return
	}
	sendJSON(w, 202, p)
}

type fixture struct {
	rt   *router
	cfg  config
	a, b *fakeGateway
}

func newFixture(t *testing.T) *fixture {
	t.Setenv("ROUTER_TEST_ENTRY", entryKey)
	t.Setenv("ROUTER_TEST_SLOT", slotKey)
	a, b := newFake(t, "a"), newFake(t, "b")
	c := config{Listen: "127.0.0.1:18690", KeyEnv: "ROUTER_TEST_ENTRY", TrustRelayOwner: true, StateFile: filepath.Join(t.TempDir(), "private", "state.json"), Slots: []slotConfig{{ID: "a", URL: a.server.URL, KeyEnv: "ROUTER_TEST_SLOT"}, {ID: "b", URL: b.server.URL, KeyEnv: "ROUTER_TEST_SLOT"}}}
	rt, err := newRouter(c)
	if err != nil {
		t.Fatal(err)
	}
	x := &fixture{rt: rt, cfg: c, a: a, b: b}
	t.Cleanup(func() { x.rt.close() })
	return x
}
func call(rt *router, method, path, owner, key, cid, contentType string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+entryKey)
	r.Header.Set("X-Muse-Owner", owner)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if cid != "" {
		r.Header.Set("X-Muse-Conversation-Id", cid)
		r.Header.Set("X-Muse-Expected-Revision", "0")
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	return w
}
func jsonCall(rt *router, method, path, owner, key, cid, body string) *httptest.ResponseRecorder {
	return call(rt, method, path, owner, key, cid, "application/json", []byte(body))
}
func object(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d want %d: %s", w.Code, status, w.Body.String())
	}
	var p map[string]any
	if json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatal("invalid json")
	}
	return p
}
func project(t *testing.T, rt *router, owner, key string) string {
	p := object(t, jsonCall(rt, "POST", "/v1/muse/conversations", owner, key, "", fmt.Sprintf(`{"client_id":"test","client_chat_id":%q,"title":"Synthetic","mode":"native","input_mode":"delta"}`, key)), 201)
	return p["id"].(string)
}
func assertStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status=%d want=%d: %s", w.Code, status, w.Body.String())
	}
}
func totalMedia(x *fixture) int   { _, a := x.a.totals(); _, b := x.b.totals(); return a + b }
func totalCreates(x *fixture) int { a, _ := x.a.totals(); b, _ := x.b.totals(); return a + b }

func TestTwoSlotsStickyLifecycleOwnerIsolationAndReadOnlyRecovery(t *testing.T) {
	x := newFixture(t)
	p1 := project(t, x.rt, ownerA, "project1")
	p2 := project(t, x.rt, ownerA, "project2")
	p3 := project(t, x.rt, ownerB, "project3")
	if x.rt.store.data.Resources[p1].Slot == x.rt.store.data.Resources[p2].Slot {
		t.Fatal("same owner projects were not distributed")
	}
	image := object(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "image1", p1, `{"model":"muse-image","prompt":"synthetic"}`), 202)
	turn := image["id"].(string)
	file := image["result"].(map[string]any)["data"].([]any)[0].(map[string]any)["file_id"].(string)
	edit := fmt.Sprintf(`{"prompt":"synthetic edit","input_reference":[{"file_id":%q}]}`, file)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/edits", ownerA, "edit1", p1, edit), 202)
	video := object(t, jsonCall(x.rt, "POST", "/v1/videos", ownerA, "video1", p1, edit), 202)
	videoID := video["resource_id"].(string)
	for _, id := range []string{turn, file, videoID} {
		if x.rt.store.data.Resources[id].Slot != x.rt.store.data.Resources[p1].Slot {
			t.Fatal("resource changed slot")
		}
	}
	before := totalCreates(x)
	for _, path := range []string{"/v1/muse/turns/" + turn, "/v1/muse/conversations/" + p1 + "/operation", "/v1/videos/" + videoID, "/v1/files/" + file} {
		assertStatus(t, jsonCall(x.rt, "GET", path, ownerA, "image1", "", ""), 200)
	}
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/muse/turns/"+turn+"/recover", ownerA, "", "", "{}"), 200)
	for _, path := range []string{"/v1/files/" + file + "/content", "/v1/videos/" + videoID + "/content"} {
		w := jsonCall(x.rt, "GET", path, ownerA, "", "", "")
		assertStatus(t, w, 200)
		if w.Body.String() != "fake-binary-content" {
			t.Fatal("binary changed")
		}
	}
	if totalCreates(x) != before {
		t.Fatal("lookup/recover/download created a task")
	}
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/muse/conversations/"+p3, ownerA, "", "", ""), 404)
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+file, ownerB, "", "", ""), 404)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/edits", ownerA, "cross-slot", p2, edit), 409)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/edits", ownerB, "cross-owner", p3, edit), 404)
	x.a.mu.Lock()
	x.a.leakList = true
	x.a.mu.Unlock()
	x.b.mu.Lock()
	x.b.leakList = true
	x.b.mu.Unlock()
	list := object(t, jsonCall(x.rt, "GET", "/v1/muse/conversations", ownerA, "", "", ""), 200)
	if len(list["data"].([]any)) != 2 || strings.Contains(fmt.Sprint(list["data"]), p3) {
		t.Fatal("list leaked owner")
	}
}
func TestIdempotencySemanticFingerprintAndOneNamespace(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "project")
	first := jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "same", p, `{"prompt":"synthetic","n":1}`)
	assertStatus(t, first, 202)
	second := jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "same", p, "{\n\"n\":1,\"prompt\":\"synthetic\"}")
	assertStatus(t, second, 202)
	if first.Body.String() != second.Body.String() || totalMedia(x) != 1 {
		t.Fatal("duplicate did not use original receipt")
	}
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "same", p, `{"prompt":"different","n":1}`), 409)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/videos", ownerA, "same", p, `{"prompt":"synthetic","n":1}`), 409)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/muse/conversations", ownerA, "different-rid", "", `{"client_id":"test","client_chat_id":"project","title":"Synthetic","mode":"native","input_mode":"delta"}`), 409)
	if totalMedia(x) != 1 {
		t.Fatal("conflicting input dispatched")
	}
}

func TestSameRIDAcrossOwnersHasIndependentNamespace(t *testing.T) {
	x := newFixture(t)
	a := project(t, x.rt, ownerA, "shared-rid")
	b := project(t, x.rt, ownerB, "shared-rid")
	if a == b || x.rt.store.data.Resources[a].Owner != ownerA || x.rt.store.data.Resources[b].Owner != ownerB || totalCreates(x) != 2 {
		t.Fatal("owners shared an idempotency namespace")
	}
}
func upload(t *testing.T, rt *router, owner, key, cid, boundary, contents string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.SetBoundary(boundary)
	part, _ := form.CreateFormFile("file", "fixture.png")
	_, _ = part.Write([]byte(contents))
	_ = form.WriteField("purpose", "vision")
	_ = form.Close()
	return call(rt, "POST", "/v1/files", owner, key, cid, form.FormDataContentType(), body.Bytes())
}
func TestMultipartBoundaryIndependentAndDefaultMaterialSlot(t *testing.T) {
	x := newFixture(t)
	first := object(t, upload(t, x.rt, ownerA, "upload", "", "boundary-one", "bytes"), 200)
	file := first["id"].(string)
	second := object(t, upload(t, x.rt, ownerA, "upload", "", "boundary-two", "bytes"), 200)
	if first["id"] != second["id"] || totalCreates(x) != 1 {
		t.Fatal("multipart boundary changed identity")
	}
	assertStatus(t, upload(t, x.rt, ownerA, "upload", "", "boundary-three", "changed"), 409)
	other := object(t, upload(t, x.rt, ownerA, "upload2", "", "boundary-four", "bytes"), 200)["id"].(string)
	if x.rt.store.data.Resources[file].Slot != x.rt.store.data.Resources[other].Slot {
		t.Fatal("default material slot changed")
	}
	p := project(t, x.rt, ownerA, "after-upload")
	if x.rt.store.data.Resources[p].Slot != x.rt.store.data.Resources[file].Slot {
		assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/edits", ownerA, "bad-ref", p, fmt.Sprintf(`{"prompt":"synthetic","input_reference":%q}`, file)), 409)
	}
	bound := object(t, upload(t, x.rt, ownerA, "bound-upload", p, "boundary-five", "bytes"), 200)["id"].(string)
	if x.rt.store.data.Resources[bound].Slot != x.rt.store.data.Resources[p].Slot {
		t.Fatal("project upload changed slot")
	}
}
func TestTransportUnknownAndRestartNeverReplayOrFailover(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "project")
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "transport-unknown", p, `{"prompt":"synthetic"}`), 502)
	if totalMedia(x) != 1 {
		t.Fatal("transport automatically replayed")
	}
	x.rt.close()
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "transport-unknown", p, `{"prompt":"synthetic"}`), 409)
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/muse/conversations/"+p, ownerA, "", "", ""), 200)
	if totalMedia(x) != 1 {
		t.Fatal("restart replayed unknown")
	}
}
func TestLostProjectResponseRecoveredByGETWithoutSecondCreate(t *testing.T) {
	x := newFixture(t)
	body := `{"client_id":"test","client_chat_id":"lost","title":"Synthetic","mode":"native","input_mode":"delta"}`
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/muse/conversations", ownerA, "lost-project", "", body), 502)
	x.rt.close()
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	project := object(t, jsonCall(x.rt, "POST", "/v1/muse/conversations", ownerA, "lost-project", "", body), 200)["id"].(string)
	if totalCreates(x) != 1 || x.rt.store.data.Resources[project].Owner != ownerA {
		t.Fatal("unknown project was recreated or not saved")
	}
}
func TestConcurrentSameRIDSingleDispatch(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "project")
	var wg sync.WaitGroup
	var successes atomic.Int32
	var failures atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "concurrent", p, `{"prompt":"synthetic"}`)
			if w.Code == 202 {
				successes.Add(1)
			} else if w.Code != 409 {
				failures.Add(1)
			}
		}()
	}
	wg.Wait()
	if totalMedia(x) != 1 || successes.Load() == 0 || failures.Load() != 0 {
		t.Fatalf("media=%d success=%d unexpected=%d", totalMedia(x), successes.Load(), failures.Load())
	}
}
func TestPersistFailureBeforeDispatchAndBeforeDelivery(t *testing.T) {
	t.Run("before-dispatch", func(t *testing.T) {
		x := newFixture(t)
		x.rt.store.write = func(string, []byte) error { return errState }
		w := jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "failure", "", `{"prompt":"synthetic"}`)
		assertStatus(t, w, 503)
		if totalCreates(x) != 0 {
			t.Fatal("dispatched without durable intent")
		}
	})
	t.Run("before-delivery", func(t *testing.T) {
		x := newFixture(t)
		p := project(t, x.rt, ownerA, "project")
		sl := x.a
		if x.rt.store.data.Resources[p].Slot == "b" {
			sl = x.b
		}
		sl.mu.Lock()
		sl.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == "POST" {
				x.rt.mu.Lock()
				x.rt.store.write = func(string, []byte) error { return errState }
				x.rt.mu.Unlock()
			}
			return false
		}
		sl.mu.Unlock()
		w := jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "failure", p, `{"prompt":"synthetic"}`)
		assertStatus(t, w, 503)
		if strings.Contains(w.Body.String(), "file-") {
			t.Fatal("delivered unsaved resource")
		}
		assertStatus(t, jsonCall(x.rt, "GET", "/v1/muse/conversations/"+p, ownerA, "", "", ""), 503)
	})
}
func TestBearerOwnerAndAdminBoundaries(t *testing.T) {
	x := newFixture(t)
	for _, tc := range []struct {
		name   string
		mutate func(*http.Request)
		status int
	}{{"bad bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong") }, 401}, {"multiple bearer", func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+entryKey) }, 401}, {"multiple owner", func(r *http.Request) { r.Header.Add("X-Muse-Owner", ownerB) }, 403}, {"owner list", func(r *http.Request) { r.Header.Set("X-Muse-Owner", ownerA+","+ownerB) }, 403}, {"uppercase owner", func(r *http.Request) { r.Header.Set("X-Muse-Owner", strings.ToUpper(ownerA)) }, 403}, {"duplicate project", func(r *http.Request) { r.Header.Add("X-Muse-Conversation-Id", "mcv-evil") }, 400}} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/models", nil)
			r.Header.Set("Authorization", "Bearer "+entryKey)
			r.Header.Set("X-Muse-Owner", ownerA)
			if tc.name == "duplicate project" {
				r.Header.Set("X-Muse-Conversation-Id", "mcv-original")
			}
			tc.mutate(r)
			w := httptest.NewRecorder()
			x.rt.ServeHTTP(w, r)
			assertStatus(t, w, tc.status)
		})
	}
	for _, path := range []string{"/setup", "/setup/status", "/health", "/admin", "/v1/models?url=https://evil.example"} {
		assertStatus(t, jsonCall(x.rt, "GET", path, ownerA, "", "", ""), 404)
	}
	if totalCreates(x) != 0 {
		t.Fatal("unauthorized creation")
	}
}
func TestRegistryLockIdentityAndTrust(t *testing.T) {
	x := newFixture(t)
	if rt, err := newRouter(x.cfg); err == nil {
		rt.close()
		t.Fatal("second process acquired state")
	}
	x.rt.close()
	removed := x.cfg
	removed.Slots = removed.Slots[:1]
	if rt, err := newRouter(removed); err == nil {
		rt.close()
		t.Fatal("historical slot removed")
	}
	changed := x.cfg
	changed.Slots = append([]slotConfig{}, x.cfg.Slots...)
	changed.Slots[0].URL = x.b.server.URL
	if rt, err := newRouter(changed); err == nil {
		rt.close()
		t.Fatal("historical slot endpoint changed")
	}
	untrusted := x.cfg
	untrusted.TrustRelayOwner = false
	if rt, err := newRouter(untrusted); err == nil {
		rt.close()
		t.Fatal("trust enabled implicitly")
	}
	remote := x.cfg
	remote.Slots = append([]slotConfig{}, x.cfg.Slots...)
	remote.Slots[0].URL = "http://example.com"
	if _, _, _, err := makeSlots(remote); err == nil {
		t.Fatal("insecure remote permitted")
	}
	for _, address := range []string{"https://user:secret@example.com", "https://example.com/setup", "https://example.com?target=x"} {
		remote.Slots[0].URL = address
		if _, _, _, err := makeSlots(remote); err == nil {
			t.Fatal("unsafe registry address permitted")
		}
	}
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
}
func TestLegacyFallbackSecondOwnerCheck(t *testing.T) {
	x := newFixture(t)
	legacy := "file-legacy"
	x.a.mu.Lock()
	x.a.resources[legacy] = map[string]any{"id": legacy, "object": "file"}
	x.a.owners[legacy] = ownerA
	x.a.mu.Unlock()
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+legacy, ownerA, "", "", ""), 404)
	x.rt.close()
	x.cfg.LegacyDefaultSlot = "a"
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+legacy, ownerB, "", "", ""), 404)
	if _, ok := x.rt.store.data.Resources[legacy]; ok {
		t.Fatal("failed legacy owner check bound resource")
	}
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+legacy, ownerA, "", "", ""), 200)
	if x.rt.store.data.Resources[legacy].Owner != ownerA {
		t.Fatal("legacy resource not saved")
	}
}
func TestRedirectAndSafeErrors(t *testing.T) {
	x := newFixture(t)
	var target atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { target.Add(1); w.WriteHeader(200) }))
	defer other.Close()
	for _, f := range []*fakeGateway{x.a, x.b} {
		f.mu.Lock()
		f.hook = func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Location", other.URL+"/secret")
			http.Error(w, "raw secret-owner prompt credential", 307)
			return true
		}
		f.mu.Unlock()
	}
	w := jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "redirect", "", `{"prompt":"synthetic"}`)
	assertStatus(t, w, 502)
	if target.Load() != 0 || strings.Contains(w.Body.String(), "credential") || strings.Contains(w.Body.String(), other.URL) {
		t.Fatal("redirect followed or error leaked")
	}
	transport := x.rt.client.Transport.(*http.Transport)
	if transport.Proxy != nil {
		t.Fatal("environment proxy enabled")
	}
}
func TestCapabilitiesAndModelsIntersectionPartialFailsExplicitly(t *testing.T) {
	x := newFixture(t)
	cap := object(t, jsonCall(x.rt, "GET", "/v1/muse/capabilities", ownerA, "", "", ""), 200)
	if cap["async_images"] != false || cap["native_conversations"] != true {
		t.Fatal("capabilities overstated")
	}
	models := object(t, jsonCall(x.rt, "GET", "/v1/models", ownerA, "", "", ""), 200)
	if len(models["data"].([]any)) != 1 {
		t.Fatal("models not intersection")
	}
	x.b.server.Close()
	w := jsonCall(x.rt, "GET", "/v1/muse/capabilities", ownerA, "", "", "")
	assertStatus(t, w, 503)
	if !strings.Contains(w.Body.String(), "pool_view_incomplete") {
		t.Fatal("partial view not explicit")
	}
}
func TestSSEStreamsAndPersistsResources(t *testing.T) {
	x := newFixture(t)
	w := jsonCall(x.rt, "POST", "/v1/chat/completions", ownerA, "stream", "", `{"model":"muse-default","messages":[{"role":"user","content":"synthetic"}],"stream":true}`)
	assertStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal("stream incomplete")
	}
	var id string
	for resource := range x.rt.store.data.Resources {
		if strings.HasPrefix(resource, "file-") {
			id = resource
		}
	}
	if id == "" {
		t.Fatal("SSE id not persisted")
	}
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+id, ownerA, "", "", ""), 200)
	before := totalMedia(x)
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/chat/completions", ownerA, "stream", "", `{"model":"muse-default","messages":[{"role":"user","content":"synthetic"}],"stream":true}`), 409)
	if totalMedia(x) != before {
		t.Fatal("stream replayed")
	}
}
func TestStateSymlinkAndCorruptionFailClosed(t *testing.T) {
	x := newFixture(t)
	x.rt.close()
	if err := os.WriteFile(x.cfg.StateFile, []byte(`{"version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if rt, err := newRouter(x.cfg); err == nil {
		rt.close()
		t.Fatal("corrupt state accepted")
	}
	path := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(x.cfg.StateFile, path); err != nil {
		t.Skip("symlinks unavailable for this Windows account")
	}
	if _, err := privateRead(path, 1<<20); err == nil {
		t.Fatal("symlink read")
	}
}
func TestRequestReferenceShapesChecked(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "p")
	q := project(t, x.rt, ownerB, "q")
	u := object(t, upload(t, x.rt, ownerA, "upload", p, "boundary", "bytes"), 200)["id"].(string)
	for i, body := range []string{fmt.Sprintf(`{"messages":[{"content":[{"type":"file","file":{"file_id":%q}}]}]}`, u), fmt.Sprintf(`{"image_url":{"url":"/v1/files/%s/content"}}`, u), fmt.Sprintf(`{"input_reference":"https://gateway.example/v1/files/%s/content"}`, u)} {
		assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/edits", ownerB, fmt.Sprint("bad", i), q, body), 404)
	}
}

func TestBillingTaskUnknownLookupRemainsOnOriginalSlotAndOwner(t *testing.T) {
	x := newFixture(t)
	task := strings.Repeat("c", 64)
	r := httptest.NewRequest("POST", "/v1/images/generations", strings.NewReader(`{"prompt":"synthetic"}`))
	r.Header.Set("Authorization", "Bearer "+entryKey)
	r.Header.Set("X-Muse-Owner", ownerA)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", task)
	r.Header.Set("X-Muse-Billing-Task", task)
	w := httptest.NewRecorder()
	x.rt.ServeHTTP(w, r)
	assertStatus(t, w, 502)
	x.rt.close()
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := object(t, jsonCall(x.rt, "GET", "/v1/muse/billing-tasks/"+task, ownerA, "", "", ""), 200)
	turn := p["id"].(string)
	file := p["result"].(map[string]any)["data"].([]any)[0].(map[string]any)["file_id"].(string)
	if x.rt.store.data.Resources[turn].Slot != x.rt.store.data.Intents[digest(ownerA+"\x00"+task)].Slot {
		t.Fatal("task lookup switched slot")
	}
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+file, ownerA, "", "", ""), 200)
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/muse/billing-tasks/"+task, ownerB, "", "", ""), 404)
	w = httptest.NewRecorder()
	x.rt.ServeHTTP(w, r.Clone(r.Context()))
	assertStatus(t, w, 409) // consumed original body conflicts and cannot dispatch.
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", `{"prompt":"synthetic"}`), 409)
	if totalMedia(x) != 1 {
		t.Fatal("task lookup or unknown retry generated")
	}
}
func TestUnhealthySlotOnlyAffectsNewAssignments(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "original")
	bound := x.rt.store.data.Resources[p].Slot
	unhealthy := x.a
	if bound == "b" {
		unhealthy = x.b
	}
	unhealthy.mu.Lock()
	unhealthy.unavailable = true
	unhealthy.mu.Unlock()
	q := project(t, x.rt, ownerA, "new")
	if x.rt.store.data.Resources[q].Slot == bound {
		t.Fatal("new project selected unhealthy slot")
	}
	assertStatus(t, jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "bound-still", p, `{"prompt":"synthetic"}`), 202)
	if totalMedia(x) != 1 {
		t.Fatal("bound project was replayed")
	}
}
func TestResponseResourceCollisionFailsClosed(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "p")
	q := project(t, x.rt, ownerA, "q")
	first := object(t, upload(t, x.rt, ownerA, "original-file", p, "boundary", "bytes"), 200)["id"].(string)
	f := x.a
	if x.rt.store.data.Resources[q].Slot == "b" {
		f = x.b
	}
	f.mu.Lock()
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/files" && r.Method == "POST" {
			sendJSON(w, 200, map[string]any{"id": first, "object": "file"})
			return true
		}
		return false
	}
	f.mu.Unlock()
	assertStatus(t, upload(t, x.rt, ownerA, "conflict", q, "other", "bytes"), 503)
	if x.rt.store.data.Resources[first].Slot != x.rt.store.data.Resources[p].Slot {
		t.Fatal("resource overwritten")
	}
}
func TestRequestSizeAndBinaryResponseLimit(t *testing.T) {
	x := newFixture(t)
	r := httptest.NewRequest("POST", "/v1/videos", io.LimitReader(zeroReader{}, maxRequest+1))
	r.Header.Set("Authorization", "Bearer "+entryKey)
	r.Header.Set("X-Muse-Owner", ownerA)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	x.rt.ServeHTTP(w, r)
	assertStatus(t, w, 400)
	if totalCreates(x) != 0 {
		t.Fatal("oversize dispatched")
	}
	file := object(t, upload(t, x.rt, ownerA, "size-upload", "", "boundary", "bytes"), 200)["id"].(string)
	f := x.a
	if x.rt.store.data.Resources[file].Slot == "b" {
		f = x.b
	}
	f.mu.Lock()
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/content") {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprint(maxBinary+1))
			w.WriteHeader(200)
			return true
		}
		return false
	}
	f.mu.Unlock()
	assertStatus(t, jsonCall(x.rt, "GET", "/v1/files/"+file+"/content", ownerA, "", "", ""), 502)
}

func TestRestartPreservesResourcesContextAndOriginalReceipt(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "project")
	body := `{"prompt":"synthetic"}`
	first := jsonCall(x.rt, "POST", "/v1/videos", ownerA, "video", p, body)
	v := object(t, first, 202)
	turn := v["id"].(string)
	video := v["resource_id"].(string)
	file := v["result"].(map[string]any)["file_id"].(string)
	x.rt.close()
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/muse/turns/" + turn, "/v1/videos/" + video, "/v1/files/" + file, "/v1/files/" + file + "/content"} {
		assertStatus(t, jsonCall(x.rt, "GET", path, ownerA, "", "", ""), 200)
	}
	if x.rt.store.data.Resources[turn].Context["X-Muse-Conversation-Id"] != p {
		t.Fatal("read overwrote stored creative context")
	}
	second := jsonCall(x.rt, "POST", "/v1/videos", ownerA, "video", p, body)
	assertStatus(t, second, 202)
	if first.Body.String() != second.Body.String() || totalMedia(x) != 1 {
		t.Fatal("restart lost original receipt or dispatched")
	}
}

func TestSSEMultilineAndCommitBeforeOutput(t *testing.T) {
	t.Run("multiline", func(t *testing.T) {
		x := newFixture(t)
		for _, f := range []*fakeGateway{x.a, x.b} {
			f.mu.Lock()
			f.hook = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/v1/chat/completions" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: message\ndata: {\"id\":\ndata: \"file-multiline\"}\n\ndata: [DONE]\n\n")
					return true
				}
				return false
			}
			f.mu.Unlock()
		}
		w := jsonCall(x.rt, "POST", "/v1/chat/completions", ownerA, "multiline", "", `{"messages":[],"stream":true}`)
		assertStatus(t, w, 200)
		if !strings.Contains(w.Body.String(), "[DONE]") || x.rt.store.data.Resources["file-multiline"].Owner != ownerA {
			t.Fatal("multiline SSE not delivered/persisted")
		}
	})
	t.Run("write-fails-before-event", func(t *testing.T) {
		x := newFixture(t)
		original := x.rt.store.write
		writes := 0
		x.rt.store.write = func(path string, data []byte) error {
			writes++
			if writes >= 3 {
				return errState
			}
			return original(path, data)
		}
		w := jsonCall(x.rt, "POST", "/v1/chat/completions", ownerA, "stream-failure", "", `{"messages":[],"stream":true}`)
		assertStatus(t, w, 200)
		if strings.Contains(w.Body.String(), "file-") || !x.rt.store.failed {
			t.Fatal("unpersisted event resource delivered")
		}
		assertStatus(t, jsonCall(x.rt, "GET", "/v1/models", ownerA, "", "", ""), 503)
	})
}

func TestSuccessfulTaskEmbeddedErrorsUseSafeFixedText(t *testing.T) {
	x := newFixture(t)
	for _, f := range []*fakeGateway{x.a, x.b} {
		f.mu.Lock()
		f.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == "POST" {
				sendJSON(w, 202, map[string]any{"id": "mtu-error", "state": "failed", "error": map[string]string{"code": "raw-private-secret", "message": "raw-private-secret"}})
				return true
			}
			return false
		}
		f.mu.Unlock()
	}
	w := jsonCall(x.rt, "POST", "/v1/images/generations", ownerA, "safe-error", "", `{"prompt":"synthetic"}`)
	assertStatus(t, w, 202)
	if strings.Contains(w.Body.String(), "raw-private-secret") || !strings.Contains(w.Body.String(), "upstream_operation_failed") {
		t.Fatal("embedded upstream error leaked")
	}
}

type zeroReader struct{}

func (zeroReader) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = ' '
	}
	return len(b), nil
}
