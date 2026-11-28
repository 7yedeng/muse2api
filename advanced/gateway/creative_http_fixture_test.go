package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

// This server exists only in a test binary and always uses fakeMediaClient.
// It never loads a login store, a real Key, or a real upstream connection.
func TestCreativeHTTPFixture(t *testing.T) {
	ready := os.Getenv("MUSE_CREATIVE_FIXTURE_READY")
	if ready == "" {
		t.Skip("explicit local fixture only")
	}
	g, _, seen := newCreativeFixture(t)
	done := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/__fixture/stop" {
			once.Do(func() { close(done) })
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/__fixture/state" {
			out := map[string]any{"model_calls": seen.calls.Load(), "fixture_only": true}
			rows := []any{}
			for _, c := range g.creativeState().conversations(ownerHashForTest(creativeOwnerA)) {
				hash := sha256.Sum256([]byte(c.NativeSID))
				rows = append(rows, map[string]any{"id": c.ID, "sid_sha256": hex.EncodeToString(hash[:]), "revision": c.Revision, "confirmed_revision": c.Confirmed})
			}
			out["conversations"] = rows
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		r.Host = listenAddress
		r.RemoteAddr = "127.0.0.1:22555"
		r.Header.Set("X-Muse-Owner", creativeOwnerA)
		g.ServeHTTP(w, r)
	}))
	defer server.Close()
	encoded, _ := json.Marshal(map[string]any{"url": server.URL, "key": testKey, "fixture_only": true})
	if err := os.WriteFile(ready, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(120 * time.Second):
		t.Fatal("fixture timed out")
	}
}
