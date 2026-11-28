package main

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/login"
)

func TestStandaloneOwnerCannotBeSelectedByCaller(t *testing.T) {
	g, _, seen := newCreativeFixture(t)
	g.standaloneOwnerID = creativeOwnerA
	body := map[string]any{"client_id": "test", "client_chat_id": "standalone", "mode": "native", "input_mode": "delta"}
	out := creativeJSON(t, creativeRequest(g, "POST", "/v1/muse/conversations", "", "create", "", 0, body), 201)
	if out["id"] == "" {
		t.Fatal("standalone owner was not supplied")
	}
	creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/capabilities", creativeOwnerB, "", "", 0, nil), 400)
	if seen.calls.Load() != 0 {
		t.Fatal("control call generated media")
	}
}
func TestStandaloneOwnerPersistsIndependentlyOfAPIKey(t *testing.T) {
	root := t.TempDir()
	a, err := loadStandaloneOwner(root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadStandaloneOwner(root)
	if err != nil || a != b || !creativeOwnerPattern.MatchString(a) {
		t.Fatal("owner changed across restart")
	}
}
func TestStandaloneEncryptedSnapshotAndExplicitLegacyRead(t *testing.T) {
	root := t.TempDir()
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	value, err := newLocalSnapshotStore(root, key, "", "")
	if err != nil {
		t.Fatal(err)
	}
	store := value.(*localSnapshotStore)
	snapshot := &login.SessionSnapshot{Email: "owner@example.com", Cookies: map[string]string{"hatch_sess": "fake-session"}}
	if err = store.Save(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	sealed, _ := os.ReadFile(store.path)
	if strings.Contains(string(sealed), "fake-session") {
		t.Fatal("plaintext session")
	}
	loaded, err := store.Load(context.Background())
	if err != nil || loaded.Cookies["hatch_sess"] != "fake-session" {
		t.Fatal("snapshot not restored")
	}
	legacy := filepath.Join(root, "legacy.enc")
	nonce := make([]byte, store.aead.NonceSize())
	original := store.aead.Seal(nonce, nonce, []byte(`{"hatch_sess":"legacy-fake"}`), []byte("muse2api/session/v1"))
	if err = os.WriteFile(legacy, original, 0600); err != nil {
		t.Fatal(err)
	}
	importer, err := newLocalSnapshotStore(root, key, legacy, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err = importer.Load(context.Background())
	if err != nil || loaded.Email != "owner@example.com" || loaded.Cookies["hatch_sess"] != "legacy-fake" {
		t.Fatal("legacy handoff unavailable")
	}
	if err = importer.Save(context.Background(), loaded); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(legacy)
	if string(after) != string(original) {
		t.Fatal("legacy session was overwritten")
	}
}
