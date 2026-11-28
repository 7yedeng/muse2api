package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/CoolkHz/muse-protocol-go/login"
)

// Standalone callers share one owner. A private authenticated relay can instead
// supply per-customer owners, but that mode is explicit and never public-by-default.
func (g *gateway) standaloneOwner(w http.ResponseWriter, r *http.Request) bool {
	if g.standaloneOwnerID == "" || len(r.URL.Path) < 4 || r.URL.Path[:4] != "/v1/" {
		return false
	}
	if !g.authorized(r) {
		writeError(w, 401, "invalid_api_key", "A valid instance key is required.")
		return true
	}
	if len(r.Header.Values("X-Muse-Owner")) != 0 {
		writeError(w, 400, "owner_header_not_allowed", "This standalone instance chooses its own owner.")
		return true
	}
	r.Header.Set("X-Muse-Owner", g.standaloneOwnerID)
	return false
}

func loadStandaloneOwner(root string) (string, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	if err := protectDirectory(root); err != nil {
		return "", err
	}
	path := filepath.Join(root, "owner-id")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		raw = make([]byte, 32)
		if _, err = io.ReadFull(rand.Reader, raw); err != nil {
			return "", err
		}
		raw = []byte(hex.EncodeToString(raw))
		f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return "", e
		}
		_, err = f.Write(raw)
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return "", err
	}
	if !creativeOwnerPattern.Match(raw) {
		return "", errors.New("invalid standalone owner")
	}
	hash := sha256.Sum256(append([]byte("muse2api-standalone-v1\x00"), raw...))
	return hex.EncodeToString(hash[:]), nil
}

type localSnapshotStore struct {
	path, legacy, email string
	aead                cipher.AEAD
}

var advancedSessionAAD = []byte("muse2api/advanced-session/v1")

func newLocalSnapshotStore(root, key, legacy, email string) (snapshotStore, error) {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("invalid session encryption key")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	private := filepath.Join(root, "private")
	if err = os.MkdirAll(private, 0700); err != nil {
		return nil, err
	}
	if err = protectDirectory(private); err != nil {
		return nil, err
	}
	if legacy != "" {
		if !filepath.IsAbs(legacy) || email == "" {
			return nil, errors.New("legacy import needs an explicit local file and account email")
		}
	}
	return &localSnapshotStore{filepath.Join(private, "session.enc"), legacy, email, aead}, nil
}
func (s *localSnapshotStore) Save(_ context.Context, snapshot *login.SessionSnapshot) error {
	plain, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	sealed := s.aead.Seal(nonce, nonce, plain, advancedSessionAAD)
	f, err := os.CreateTemp(filepath.Dir(s.path), ".session-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(sealed)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, s.path); err != nil {
		return err
	}
	return syncCreativeDirectory(filepath.Dir(s.path))
}
func (s *localSnapshotStore) Load(_ context.Context) (*login.SessionSnapshot, error) {
	path, aad := s.path, advancedSessionAAD
	if s.legacy != "" {
		path, aad = s.legacy, []byte("muse2api/session/v1")
	}
	sealed, err := os.ReadFile(path)
	if os.IsNotExist(err) && s.legacy == "" {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("private session unavailable")
	}
	if len(sealed) < s.aead.NonceSize() || len(sealed) > 4<<20 {
		return nil, errors.New("private session malformed")
	}
	plain, err := s.aead.Open(nil, sealed[:s.aead.NonceSize()], sealed[s.aead.NonceSize():], aad)
	if err != nil {
		return nil, errors.New("private session cannot be decrypted")
	}
	var snapshot login.SessionSnapshot
	if s.legacy != "" {
		var cookies map[string]string
		if json.Unmarshal(plain, &cookies) != nil {
			return nil, errors.New("legacy session malformed")
		}
		snapshot = login.SessionSnapshot{Email: s.email, Cookies: cookies}
	}
	if s.legacy == "" && json.Unmarshal(plain, &snapshot) != nil {
		return nil, errors.New("private snapshot malformed")
	}
	if snapshot.Cookies["hatch_sess"] == "" {
		return nil, errors.New("private session missing")
	}
	return &snapshot, nil
}
