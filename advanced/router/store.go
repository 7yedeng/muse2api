package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type binding struct {
	Owner   string            `json:"owner"`
	Slot    string            `json:"slot"`
	Context map[string]string `json:"context,omitempty"`
}
type receipt struct {
	Status int               `json:"status"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body"`
}
type intent struct {
	Slot            string            `json:"slot"`
	Fingerprint     string            `json:"fingerprint"`
	ProjectIdentity map[string]string `json:"project_identity,omitempty"`
	Reply           *receipt          `json:"reply,omitempty"`
}
type state struct {
	Version           int                 `json:"version"`
	Slots             map[string]string   `json:"slots"`
	Resources         map[string]binding  `json:"resources"`
	Intents           map[string]intent   `json:"intents"`
	Defaults          map[string]string   `json:"defaults"`
	Projects          map[string]string   `json:"projects"`
	LegacyDefaultSlot string              `json:"legacy_default_slot,omitempty"`
	Rejections        map[string]*receipt `json:"rejections,omitempty"`
}
type store struct {
	path   string
	lock   *os.File
	data   state
	failed bool
	// write is replaceable only by in-package fault-injection tests.
	write func(string, []byte) error
}

var errState = errors.New("router state unavailable")

func digest(value string) string {
	x := sha256.Sum256([]byte(value))
	return hex.EncodeToString(x[:])
}

// Inspect every existing path component: do not follow a symlink to a different
// config, state or lock location. The parent directory must be private to the
// service account, which also prevents rename races by other principals.
func safePath(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return errState
	}
	for current := absolute; ; current = filepath.Dir(current) {
		st, err := os.Lstat(current)
		if err == nil && st.Mode()&os.ModeSymlink != 0 {
			return errState
		}
		if err != nil && !os.IsNotExist(err) {
			return errState
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
	}
	return nil
}
func privateRead(path string, max int64) ([]byte, error) {
	if safePath(path) != nil {
		return nil, errState
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > max || (runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0) {
		return nil, errState
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errState
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(data)) > max {
		return nil, errState
	}
	return data, nil
}
func atomicWrite(path string, data []byte) error {
	if safePath(path) != nil {
		return errState
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".router-state-*")
	if err != nil {
		return errState
	}
	name := f.Name()
	defer os.Remove(name)
	defer f.Close()
	if f.Chmod(0600) != nil {
		return errState
	}
	if _, err = f.Write(data); err != nil {
		return errState
	}
	if f.Sync() != nil || f.Close() != nil {
		return errState
	}
	if safePath(path) != nil || os.Rename(name, path) != nil {
		return errState
	}
	if syncDirectory(dir) != nil {
		return errState
	}
	return nil
}
func openStore(path string, slots map[string]string, legacy string) (*store, error) {
	if safePath(path) != nil {
		return nil, errState
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, errState
	}
	if safePath(dir) != nil {
		return nil, errState
	}
	if st, err := os.Stat(dir); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0) {
		return nil, errState
	}
	lockPath := path + ".lock"
	if safePath(lockPath) != nil {
		return nil, errState
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, errState
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || (runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0) {
		f.Close()
		return nil, errState
	}
	if lockFile(f) != nil {
		f.Close()
		return nil, errState
	}
	s := &store{path: path, lock: f, write: atomicWrite, data: state{Version: 1, Slots: map[string]string{}, Resources: map[string]binding{}, Intents: map[string]intent{}, Defaults: map[string]string{}, Projects: map[string]string{}}}
	raw, err := privateRead(path, 256<<20)
	if err == nil {
		// Missing maps must not inherit defaults and hide truncated state.
		s.data = state{}
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&s.data) != nil || decoder.Decode(&struct{}{}) != io.EOF || s.data.Version != 1 || s.data.Slots == nil || s.data.Resources == nil || s.data.Intents == nil || s.data.Defaults == nil || s.data.Projects == nil {
			s.close()
			return nil, errState
		}
	} else if !os.IsNotExist(err) {
		s.close()
		return nil, errState
	}
	if s.data.Rejections == nil {
		s.data.Rejections = map[string]*receipt{}
	}
	for key, reply := range s.data.Rejections {
		if !ownerPattern.MatchString(key) || reply == nil || reply.Status < 400 || reply.Header["X-Muse-Dispatch-State"] != "not_dispatched" || !ownerPattern.MatchString(reply.Header["X-Muse-Billing-Task"]) {
			s.close()
			return nil, errState
		}
		if _, exists := s.data.Intents[key]; exists {
			s.close()
			return nil, errState
		}
	}
	// Existing slot identities are immutable. Keep a disabled slot in config
	// rather than deleting it or silently pointing historical IDs at a new URL.
	if s.data.LegacyDefaultSlot != "" && (slots[s.data.LegacyDefaultSlot] == "" || (legacy != "" && legacy != s.data.LegacyDefaultSlot)) {
		s.close()
		return nil, errState
	}
	if s.data.LegacyDefaultSlot == "" {
		s.data.LegacyDefaultSlot = legacy
	}
	for id, address := range s.data.Slots {
		if slots[id] != address {
			s.close()
			return nil, errState
		}
	}
	for id, b := range s.data.Resources {
		if !resourcePattern.MatchString(id) || !ownerPattern.MatchString(b.Owner) || slots[b.Slot] == "" {
			s.close()
			return nil, errState
		}
	}
	for key, in := range s.data.Intents {
		if !ownerPattern.MatchString(key) || !ownerPattern.MatchString(in.Fingerprint) || slots[in.Slot] == "" {
			s.close()
			return nil, errState
		}
	}
	for key, ik := range s.data.Projects {
		if !ownerPattern.MatchString(key) {
			s.close()
			return nil, errState
		}
		if _, ok := s.data.Intents[ik]; !ok {
			s.close()
			return nil, errState
		}
	}
	for _, id := range s.data.Defaults {
		if slots[id] == "" {
			s.close()
			return nil, errState
		}
	}
	for id, address := range slots {
		s.data.Slots[id] = address
	}
	if s.save() != nil {
		s.close()
		return nil, errState
	}
	return s, nil
}
func (s *store) save() error {
	if s.failed {
		return errState
	}
	raw, err := json.Marshal(s.data)
	if err != nil || len(raw) > 256<<20 || s.write(s.path, raw) != nil {
		s.failed = true
		return errState
	}
	return nil
}
func (s *store) close() {
	if s.lock != nil {
		unlockFile(s.lock)
		s.lock.Close()
		s.lock = nil
	}
}
