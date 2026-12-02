package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRefusalProofValidatesOriginalBodyBeforeSanitizing(t *testing.T) {
	for _, kind := range []string{"clean", "unknown", "pending", "muse", "turn", "ack", "task", "conversation", "binding", "pending-code", "invalid-code", "invalid-json", "duplicate-json", "unreadable", "non-json", "oversize", "turn-header", "conversation-header"} {
		t.Run(kind, func(t *testing.T) {
			x := newFixture(t)
			cid := project(t, x.rt, ownerA, "p")
			task := strings.Repeat("d", 64)
			var attempts atomic.Int32
			for _, f := range []*fakeGateway{x.a, x.b} {
				f.mu.Lock()
				f.hook = func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path != "/v1/images/generations" {
						return false
					}
					attempts.Add(1)
					w.Header().Set("X-Muse-Billing-Task", task)
					w.Header().Set("X-Muse-Dispatch-State", "not_dispatched")
					w.Header().Set("Content-Type", "application/json")
					value := map[string]any{"error": map[string]any{"code": "gateway_busy", "message": "private raw upstream text"}}
					switch kind {
					case "unknown":
						value["state"] = "unknown"
					case "pending":
						value["status"] = "in_progress"
					case "muse":
						value["muse"] = map[string]any{"state": "unknown", "turn_id": "mtu-original"}
					case "turn":
						value["turn_id"] = "mtu-original"
					case "ack":
						value["object"] = "video"
						value["id"] = "video-original"
					case "task":
						value["billing_task_id"] = strings.Repeat("e", 64)
					case "conversation":
						value["conversation_id"] = "mcv-other"
					case "binding":
						value["binding"] = map[string]any{"conversation_id": cid, "expected_revision": 999}
					case "pending-code":
						value["error"] = map[string]any{"code": "creative_operation_unknown"}
					case "invalid-code":
						value["error"] = map[string]any{"code": []any{"unknown"}}
					case "non-json":
						w.Header().Set("Content-Type", "text/plain")
					case "oversize":
						value["padding"] = strings.Repeat("x", maxProofBody)
					case "turn-header":
						w.Header().Set("X-Muse-Turn-Id", "mtu-original")
					case "conversation-header":
						w.Header().Set("X-Muse-Conversation-Id", "mcv-other")
					case "unreadable":
						w.Header().Set("Content-Length", "10000")
					}
					w.WriteHeader(409)
					if kind == "invalid-json" {
						_, _ = w.Write([]byte("{"))
					} else if kind == "duplicate-json" {
						_, _ = w.Write([]byte(`{"state":"unknown","state":"failed","error":{"code":"gateway_busy"}}`))
					} else {
						_ = json.NewEncoder(w).Encode(value)
					}
					return true
				}
				f.mu.Unlock()
			}
			w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, cid, task, `{"prompt":"synthetic"}`)
			if kind == "clean" {
				assertStatus(t, w, 409)
				assertProof(t, w, task, true)
			} else {
				assertStatus(t, w, 502)
				assertProof(t, w, task, false)
			}
			if strings.Contains(w.Body.String(), "private raw") || strings.Contains(w.Body.String(), "mtu-original") {
				t.Fatal("unsafe raw body leaked")
			}
			w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, cid, task, `{"prompt":"synthetic"}`)
			assertStatus(t, w, 409)
			assertProof(t, w, task, kind == "clean")
			if attempts.Load() != 1 {
				t.Fatal("refusal validation failure replayed creation")
			}
		})
	}
}

func TestRefusalProofChecksEveryErrorCodeAndType(t *testing.T) {
	cases := []struct {
		name     string
		body     map[string]any
		accepted bool
	}{
		{"safe-top-code", map[string]any{"code": "gateway_busy"}, true},
		{"safe-top-type", map[string]any{"type": "invalid_request"}, true},
		{"safe-nested-and-top", map[string]any{"code": "invalid_request", "type": "invalid_request_error", "error": map[string]any{"code": "gateway_busy", "type": "invalid_request_error"}}, true},
		{"top-unknown-code", map[string]any{"code": "upstream_state_unknown"}, false},
		{"top-pending-type", map[string]any{"type": "pending"}, false},
		{"top-unknown-type", map[string]any{"type": "unknown"}, false},
		{"top-invalid-code", map[string]any{"code": []any{"gateway_busy"}}, false},
		{"top-invalid-type", map[string]any{"type": nil}, false},
		{"top-safe-code-hidden-unknown-type", map[string]any{"code": "gateway_busy", "type": "upstream_state_unknown"}, false},
		{"top-unknown-code-safe-type", map[string]any{"code": "upstream_state_unknown", "type": "gateway_busy"}, false},
		{"nested-safe-top-unknown-code", map[string]any{"code": "upstream_state_unknown", "error": map[string]any{"code": "gateway_busy"}}, false},
		{"nested-safe-top-pending-type", map[string]any{"type": "creative_operation_pending", "error": map[string]any{"code": "gateway_busy"}}, false},
		{"nested-safe-top-invalid-type", map[string]any{"type": []any{"pending"}, "error": map[string]any{"code": "gateway_busy"}}, false},
		{"nested-safe-code-hidden-unknown-type", map[string]any{"error": map[string]any{"code": "gateway_busy", "type": "upstream_state_unknown"}}, false},
		{"nested-unknown-code-safe-type", map[string]any{"error": map[string]any{"code": "operation_dispatch_unknown", "type": "gateway_busy"}}, false},
		{"top-safe-nested-invalid-type", map[string]any{"code": "gateway_busy", "error": map[string]any{"type": false}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := newFixture(t)
			task := strings.Repeat("d", 64)
			var attempts atomic.Int32
			for _, f := range []*fakeGateway{x.a, x.b} {
				f.mu.Lock()
				f.hook = func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path != "/v1/images/generations" {
						return false
					}
					attempts.Add(1)
					w.Header().Set("X-Muse-Billing-Task", task)
					w.Header().Set("X-Muse-Dispatch-State", "not_dispatched")
					sendJSON(w, 409, tc.body)
					return true
				}
				f.mu.Unlock()
			}
			w := taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, `{"prompt":"synthetic"}`)
			if tc.accepted {
				assertStatus(t, w, 409)
			} else {
				assertStatus(t, w, 502)
			}
			assertProof(t, w, task, tc.accepted)
			w = taskCall(x.rt, "POST", "/v1/images/generations", ownerA, task, "", task, `{"prompt":"synthetic"}`)
			assertStatus(t, w, 409)
			assertProof(t, w, task, tc.accepted)
			if attempts.Load() != 1 {
				t.Fatal("conflicting proof caused a replay")
			}
		})
	}
}

func TestRouterToPythonClientDoesNotWashContradictoryProof(t *testing.T) {
	python, err := exec.LookPath("python")
	if err != nil {
		python, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Skip("Python is not installed for cross-language integration")
	}
	_, source, _, _ := runtime.Caller(0)
	scriptDir := filepath.Join(filepath.Dir(source), "..", "..", "skills", "muse2api-project", "scripts")
	for _, kind := range []string{"clean", "state", "top-code", "top-type", "nested-type"} {
		contradictory := kind != "clean"
		t.Run(kind, func(t *testing.T) {
			x := newFixture(t)
			cid := project(t, x.rt, ownerA, "p")
			task := strings.Repeat("d", 64)
			var attempts atomic.Int32
			for _, f := range []*fakeGateway{x.a, x.b} {
				f.mu.Lock()
				f.hook = func(w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path != "/v1/images/generations" {
						return false
					}
					attempts.Add(1)
					w.Header().Set("X-Muse-Billing-Task", task)
					w.Header().Set("X-Muse-Dispatch-State", "not_dispatched")
					body := map[string]any{"error": map[string]string{"code": "gateway_busy"}}
					switch kind {
					case "state":
						body["state"] = "unknown"
						body["muse"] = map[string]string{"state": "unknown", "turn_id": "mtu-existing"}
					case "top-code":
						body["code"] = "upstream_state_unknown"
					case "top-type":
						body["type"] = "pending"
					case "nested-type":
						body["error"] = map[string]string{"code": "gateway_busy", "type": "upstream_state_unknown"}
					}
					sendJSON(w, 409, body)
					return true
				}
				f.mu.Unlock()
			}
			// This tiny trusted relay adds only its internal owner/key/task headers;
			// Python uses real urllib HTTP against the running Router, not a replay
			// of a JSON fixture or a hand-constructed CloudError.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer public-offline-key" {
					w.WriteHeader(401)
					return
				}
				r.Header.Set("Authorization", "Bearer "+entryKey)
				r.Header.Set("X-Muse-Owner", ownerA)
				if r.Method == "POST" {
					r.Header.Set("X-Muse-Billing-Task", r.Header.Get("Idempotency-Key"))
				}
				x.rt.ServeHTTP(w, r)
			}))
			defer server.Close()
			program := `import hashlib,json,pathlib,sys
sys.path.insert(0,sys.argv[1])
import muse_cloud as c
c.BASE_URL=sys.argv[2]
client=c.Client(key_loader=lambda:'public-offline-key',state_dir=sys.argv[3]).with_options(conversation_id=sys.argv[4],expected_revision=0)
rid=sys.argv[5];bad=sys.argv[6]=='true'
for attempt in range(2):
 try: client.create('/v1/images/generations',{'prompt':'synthetic'},[],rid)
 except c.CloudError as exc:
  assert exc.unknown is bad,(exc.code,exc.unknown,bad)
  assert (exc.dispatch_proof is None) is bad
 else: raise AssertionError('creation unexpectedly succeeded')
record=json.loads((pathlib.Path(sys.argv[3])/client.scope/(hashlib.sha256(rid.encode()).hexdigest()+'.json')).read_text())
assert (record['state']=='not_dispatched') is (not bad),record
print('router-python-proof-ok')`
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// Canonical receipt filenames are deliberately long hashes; keep the
			// temporary root short enough for legacy Windows MAX_PATH behavior.
			stateDir, err := os.MkdirTemp("", "msp-")
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Dir(stateDir) != filepath.Clean(os.TempDir()) {
				t.Fatal("unexpected temporary root")
			}
			defer os.RemoveAll(stateDir)
			cmd := exec.CommandContext(ctx, python, "-B", "-c", program, scriptDir, server.URL, stateDir, cid, task, fmt.Sprint(contradictory))
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("Router/Python integration: %v: %s", err, output)
			}
			if attempts.Load() != 1 {
				t.Fatal("Python integration replayed creation")
			}
		})
	}
}
