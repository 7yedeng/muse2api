package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func assertProof(t *testing.T, w *httptest.ResponseRecorder, task string, want bool) {
	t.Helper()
	state := w.Header().Get("X-Muse-Dispatch-State")
	if want {
		if state != "not_dispatched" || w.Header().Get("X-Muse-Billing-Task") != task {
			t.Fatalf("missing safe rejection proof: %v", w.Header())
		}
	} else if state != "" {
		t.Fatalf("unsafe dispatch proof: %v", w.Header())
	}
}

func TestLocalNoDispatchProofIsDurableOwnerScopedAndBlocksRID(t *testing.T) {
	for _, scenario := range []string{"invalid-json", "cross-slot", "no-healthy-slot", "unknown-route"} {
		t.Run(scenario, func(t *testing.T) {
			x := newFixture(t)
			task := strings.Repeat("d", 64)
			path := "/v1/images/generations"
			body := `{"prompt":"synthetic"}`
			cid := ""
			want := 400
			switch scenario {
			case "invalid-json":
				body = "{"
			case "cross-slot":
				p := project(t, x.rt, ownerA, "p")
				q := project(t, x.rt, ownerA, "q")
				file := object(t, upload(t, x.rt, ownerA, "upload", q, "boundary", "bytes"), 200)["id"].(string)
				cid = p
				body = `{"prompt":"synthetic","input_reference":{"file_id":"` + file + `"}}`
				want = 409
			case "no-healthy-slot":
				for _, f := range []*fakeGateway{x.a, x.b} {
					f.mu.Lock()
					f.unavailable = true
					f.mu.Unlock()
				}
				want = 503
			case "unknown-route":
				path = "/v1/not-a-creative-route"
				want = 404
			}
			before := totalCreates(x)
			w := taskCall(x.rt, "POST", path, ownerA, task, cid, task, body)
			assertStatus(t, w, want)
			assertProof(t, w, task, true)
			if totalCreates(x) != before {
				t.Fatal("local rejection dispatched creation")
			}
			first := w.Body.String()
			w = taskCall(x.rt, "POST", path, ownerA, task, cid, task, body)
			assertStatus(t, w, want)
			assertProof(t, w, task, true)
			if w.Body.String() != first {
				t.Fatal("rejection cache changed")
			}
			x.rt.close()
			var err error
			x.rt, err = newRouter(x.cfg)
			if err != nil {
				t.Fatal(err)
			}
			w = taskCall(x.rt, "GET", "/v1/muse/billing-tasks/"+task, ownerA, "", "", task, "")
			p := object(t, w, 200)
			assertProof(t, w, task, true)
			if p["state"] != "failed" || p["billing_task_id"] != task || p["dispatch_state"] != "not_dispatched" {
				t.Fatal("rejection lookup not terminal")
			}
			w = taskCall(x.rt, "GET", "/v1/muse/billing-tasks/"+task, ownerB, "", "", task, "")
			assertStatus(t, w, 404)
			assertProof(t, w, task, false)
			// A corrected body cannot resurrect the already rejected billing ID.
			w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, `{"prompt":"corrected"}`)
			assertStatus(t, w, want)
			assertProof(t, w, task, true)
			if totalCreates(x) != before {
				t.Fatal("rejected ID later generated")
			}
		})
	}
}

func TestDispatchAttemptACKUnknownAndExistingIntentNeverInventProof(t *testing.T) {
	for _, scenario := range []string{"ack", "transport-unknown", "upstream-error"} {
		t.Run(scenario, func(t *testing.T) {
			x := newFixture(t)
			p := project(t, x.rt, ownerA, "p")
			task := strings.Repeat("d", 64)
			want := 202
			switch scenario {
			case "transport-unknown":
				task = strings.Repeat("c", 64)
				want = 502
			case "upstream-error":
				want = 409
				for _, f := range []*fakeGateway{x.a, x.b} {
					f.mu.Lock()
					f.hook = func(w http.ResponseWriter, r *http.Request) bool {
						if r.Method == "POST" {
							sendJSON(w, 409, map[string]any{"error": map[string]string{"code": "pending"}})
							return true
						}
						return false
					}
					f.mu.Unlock()
				}
			}
			w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, `{"prompt":"synthetic"}`)
			assertStatus(t, w, want)
			assertProof(t, w, task, false)
			w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, "{")
			assertStatus(t, w, 400)
			assertProof(t, w, task, false)
			w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, `{"prompt":"changed"}`)
			assertStatus(t, w, 409)
			assertProof(t, w, task, false)
		})
	}
}

func TestGatewayRejectionProofCachesAndReadOnlyLookupRestoresIt(t *testing.T) {
	x := newFixture(t)
	task := strings.Repeat("d", 64)
	for _, f := range []*fakeGateway{x.a, x.b} {
		f := f
		f.mu.Lock()
		f.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/v1/images/generations" {
				return false
			}
			f.ops[r.Header.Get("X-Muse-Owner")+"\x00"+task] = map[string]any{"object": "muse.billing_task", "state": "failed", "dispatch_state": "not_dispatched", "billing_task_id": task}
			w.Header().Set("X-Muse-Billing-Task", task)
			w.Header().Set("X-Muse-Dispatch-State", "not_dispatched")
			sendJSON(w, 429, map[string]any{"error": map[string]string{"code": "gateway_busy"}})
			return true
		}
		f.mu.Unlock()
	}
	w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, `{"prompt":"synthetic"}`)
	assertStatus(t, w, 429)
	assertProof(t, w, task, true)
	first := w.Body.String()
	w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, `{"prompt":"synthetic"}`)
	assertStatus(t, w, 429)
	assertProof(t, w, task, true)
	if w.Body.String() != first {
		t.Fatal("Gateway rejection receipt changed")
	}
	x.rt.close()
	var err error
	x.rt, err = newRouter(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	w = taskCall(x.rt, "GET", "/v1/muse/billing-tasks/"+task, ownerA, "", "", task, "")
	p := object(t, w, 200)
	assertProof(t, w, task, true)
	if p["state"] != "failed" {
		t.Fatal("rejection lookup not recovered")
	}
	if totalMedia(x) != 0 {
		t.Fatal("Gateway refusal proof created output")
	}
}

func TestInvalidGatewayDispatchProofRejected(t *testing.T) {
	for _, kind := range []string{"duplicate", "wrong-task", "success", "wrong-value", "unproven-get"} {
		t.Run(kind, func(t *testing.T) {
			x := newFixture(t)
			task := strings.Repeat("d", 64)
			for _, f := range []*fakeGateway{x.a, x.b} {
				f.mu.Lock()
				f.hook = func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path == "/v1/muse/capabilities" {
						return false
					}
					w.Header().Set("X-Muse-Billing-Task", task)
					w.Header().Set("X-Muse-Dispatch-State", "not_dispatched")
					if kind == "duplicate" {
						w.Header().Add("X-Muse-Dispatch-State", "not_dispatched")
					}
					if kind == "wrong-task" {
						w.Header().Set("X-Muse-Billing-Task", strings.Repeat("e", 64))
					}
					if kind == "wrong-value" {
						w.Header().Set("X-Muse-Dispatch-State", "unknown")
					}
					status := 409
					if kind == "success" || (kind == "unproven-get" && r.Method == "GET") {
						status = 200
					}
					sendJSON(w, status, map[string]any{"state": "unknown", "billing_task_id": task})
					return true
				}
				f.mu.Unlock()
			}
			w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, `{"prompt":"synthetic"}`)
			if kind == "unproven-get" {
				assertStatus(t, w, 502)
				assertProof(t, w, task, false)
				w = taskCall(x.rt, "GET", "/v1/muse/billing-tasks/"+task, ownerA, "", "", task, "")
			}
			assertStatus(t, w, 502)
			assertProof(t, w, task, false)
		})
	}
}

func TestConcurrentIntentPreventsLateLocalRefusalProof(t *testing.T) {
	x := newFixture(t)
	p := project(t, x.rt, ownerA, "p")
	task := strings.Repeat("d", 64)
	entered := make(chan struct{})
	release := make(chan struct{})
	f := x.a
	if x.rt.store.data.Resources[p].Slot == "b" {
		f = x.b
	}
	f.mu.Lock()
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "POST" {
			close(entered)
			<-release
		}
		return false
	}
	f.mu.Unlock()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, `{"prompt":"synthetic"}`)
		if w.Header().Get("X-Muse-Dispatch-State") != "" {
			t.Error("in-flight creator got proof")
		}
	}()
	<-entered
	w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, p, task, "{")
	assertStatus(t, w, 400)
	assertProof(t, w, task, false)
	close(release)
	wg.Wait()
	if totalMedia(x) != 1 {
		t.Fatal("concurrency test changed generation count")
	}
}

func TestLocalRefusalProofRequiresSuccessfulPersistence(t *testing.T) {
	x := newFixture(t)
	task := strings.Repeat("d", 64)
	x.rt.store.write = func(string, []byte) error { return errState }
	w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, "{")
	assertStatus(t, w, 503)
	assertProof(t, w, task, false)
	w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, "{")
	assertStatus(t, w, 503)
	assertProof(t, w, task, false)
	if totalCreates(x) != 0 {
		t.Fatal("failed local rejection persistence dispatched")
	}
}

// A body read can pause before prepare; an earlier durable rejection must win
// over that paused valid request rather than allowing it to submit later.
type pausedBody struct {
	entered chan struct{}
	release chan struct{}
	reader  io.Reader
	once    sync.Once
}

func (p *pausedBody) Read(b []byte) (int, error) {
	p.once.Do(func() { close(p.entered); <-p.release })
	return p.reader.Read(b)
}
func (p *pausedBody) Close() error { return nil }
func TestDurableRejectionPreventsEarlierPausedRequestDispatch(t *testing.T) {
	x := newFixture(t)
	task := strings.Repeat("d", 64)
	body := &pausedBody{entered: make(chan struct{}), release: make(chan struct{}), reader: strings.NewReader(`{"prompt":"synthetic"}`)}
	r := httptest.NewRequest("POST", "/v1/images/generations", nil)
	r.Body = body
	r.Header.Set("Authorization", "Bearer "+entryKey)
	r.Header.Set("X-Muse-Owner", ownerA)
	r.Header.Set("Idempotency-Key", task)
	r.Header.Set("X-Muse-Billing-Task", task)
	r.Header.Set("Content-Type", "application/json")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w := httptest.NewRecorder()
		x.rt.ServeHTTP(w, r)
		if w.Code != 400 || w.Header().Get("X-Muse-Dispatch-State") != "not_dispatched" {
			t.Error("paused request bypassed durable rejection")
		}
	}()
	<-body.entered
	w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, "{")
	assertStatus(t, w, 400)
	assertProof(t, w, task, true)
	close(body.release)
	wg.Wait()
	if totalCreates(x) != 0 {
		t.Fatal("previously rejected ID was submitted")
	}
}
