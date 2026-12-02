package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const creativeProtocol = "muse-creative-v1"

var conversationPattern = regexp.MustCompile(`^mcv-[0-9a-f]{48}$`)
var turnPattern = regexp.MustCompile(`^mtu-[0-9a-f]{48}$`)
var creativeOwnerPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var creativeSIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

type creativeConversation struct {
	ID              string `json:"id"`
	Owner           string `json:"owner"`
	UpstreamBinding string `json:"upstream_binding"`
	NativeSID       string `json:"native_sid"`
	ClientID        string `json:"client_id"`
	ClientChatID    string `json:"client_chat_id"`
	Title           string `json:"title,omitempty"`
	Revision        int64  `json:"revision"`
	Confirmed       int64  `json:"confirmed_revision"`
	LastMessage     string `json:"last_message,omitempty"`
	Pending         string `json:"pending,omitempty"`
	CreatedAt       int64  `json:"created_at"`
}

type creativeRef struct {
	FileID string `json:"file_id,omitempty"`
	SHA256 string `json:"sha256"`
	Mime   string `json:"mime_type"`
}

type creativeTurn struct {
	ID              string        `json:"id"`
	Owner           string        `json:"owner"`
	Conversation    string        `json:"conversation_id"`
	UpstreamBinding string        `json:"upstream_binding"`
	Fingerprint     string        `json:"fingerprint"`
	BillingTaskID   string        `json:"billing_task_id,omitempty"`
	Endpoint        string        `json:"endpoint"`
	Kind            string        `json:"kind"`
	RequestedN      int           `json:"output_limit"`
	Async           bool          `json:"async,omitempty"`
	State           string        `json:"state"`
	Revision        int64         `json:"revision"`
	MessageID       string        `json:"native_message_id,omitempty"`
	PreviousMessage string        `json:"previous_message,omitempty"`
	TaskID          string        `json:"task_id,omitempty"`
	OutputFiles     []string      `json:"output_files,omitempty"`
	References      []creativeRef `json:"references,omitempty"`
	Progress        int           `json:"progress"`
	ErrorCode       string        `json:"error_code,omitempty"`
	CreatedAt       int64         `json:"created_at"`
	CompletedAt     int64         `json:"completed_at,omitempty"`
}

type creativeIndex struct {
	Resource    string `json:"resource"`
	Fingerprint string `json:"fingerprint"`
}
type creativeState struct {
	Version       int                              `json:"version"`
	Conversations map[string]*creativeConversation `json:"conversations"`
	Turns         map[string]*creativeTurn         `json:"turns"`
	Idempotency   map[string]creativeIndex         `json:"idempotency"`
}
type creativeStore struct {
	mu       sync.Mutex
	root     string
	state    creativeState
	lock     *os.File
	closed   bool
	poisoned bool
	// Private deterministic fault seam; nil performs the real persistence path.
	// It is not configured from environment, HTTP or production settings.
	persistFault func(stage string) error
}

func creativeDigest(value any) string {
	data, _ := json.Marshal(value)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func openCreativeStore(root string) (*creativeStore, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	lock, err := lockCreativeStore(filepath.Join(root, "writer.lock"))
	if err != nil {
		return nil, err
	}
	s := &creativeStore{root: root, lock: lock, state: creativeState{Version: 1, Conversations: map[string]*creativeConversation{}, Turns: map[string]*creativeTurn{}, Idempotency: map[string]creativeIndex{}}}
	data, err := os.ReadFile(filepath.Join(root, "state.json"))
	if err != nil && !os.IsNotExist(err) {
		s.close()
		return nil, errors.New("creative state unreadable")
	}
	if err == nil {
		if len(data) > 32<<20 || json.Unmarshal(data, &s.state) != nil || s.state.Version != 1 || s.state.Conversations == nil || s.state.Turns == nil || s.state.Idempotency == nil {
			s.close()
			return nil, errors.New("creative state invalid")
		}
		if err = validateCreativeState(s.state); err != nil {
			s.close()
			return nil, err
		}
		for _, t := range s.state.Turns {
			if t.State == "reserved" {
				// v1 never calls the SDK before running is durably committed.
				// Thus a persisted reserved slot is known not dispatched. Keep
				// its identity, resolve it, and allow a distinct next operation.
				t.State, t.ErrorCode = "failed", "not_dispatched"
				t.CompletedAt = time.Now().Unix()
				c := s.state.Conversations[t.Conversation]
				c.Pending, c.Confirmed = "", t.Revision
			} else if t.State == "running" {
				t.State = "unknown"
				t.ErrorCode = "interrupted_before_outcome_known"
			}
		}
		if err = s.persist(s.state); err != nil {
			s.close()
			return nil, err
		}
	}
	return s, nil
}

func creativeMessageID(id string) bool {
	return id != "" && len(id) <= 512 && strings.IndexFunc(id, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) < 0
}

// validateCreativeState checks referential integrity before recovery mutates a
// loaded snapshot. In particular, an active turn must be the conversation's
// unique latest pending slot, so damaged state cannot silently unlock a SID.
func validateCreativeState(state creativeState) error {
	invalid := func() error { return errors.New("creative state associations invalid") }
	if len(state.Conversations) > 10000 || len(state.Turns) > 100000 {
		return invalid()
	}
	byRevision := map[string]map[int64]*creativeTurn{}
	for id, c := range state.Conversations {
		if c == nil || c.ID != id || !conversationPattern.MatchString(id) || c.Owner == "" || c.UpstreamBinding == "" || !creativeSIDPattern.MatchString(c.NativeSID) || c.Revision < 0 || c.Confirmed < 0 || c.Confirmed > c.Revision || c.Revision > int64(len(state.Turns)) || !creativeToken(c.ClientID, 128) || !creativeToken(c.ClientChatID, 128) || c.CreatedAt <= 0 || (c.LastMessage != "" && !creativeMessageID(c.LastMessage)) {
			return invalid()
		}
		byRevision[id] = map[int64]*creativeTurn{}
	}
	tasks := map[string]bool{}
	for id, t := range state.Turns {
		if t == nil {
			return invalid()
		}
		c := state.Conversations[t.Conversation]
		if t.ID != id || !turnPattern.MatchString(id) || c == nil || c.Owner != t.Owner || c.UpstreamBinding != t.UpstreamBinding || t.Fingerprint == "" || !validBillingTask(t.BillingTaskID) || t.Revision <= 0 || t.Revision > c.Revision || t.CreatedAt <= 0 || t.Progress < 0 || t.Progress > 100 || len(t.References) > 4 || (t.MessageID != "" && !creativeMessageID(t.MessageID)) || (t.PreviousMessage != "" && !creativeMessageID(t.PreviousMessage)) {
			return invalid()
		}
		if t.RequestedN == 0 {
			t.RequestedN = 1 // Early candidate-v1 snapshots did not store this field.
		}
		if t.RequestedN < 1 || t.RequestedN > 4 || len(t.OutputFiles) > t.RequestedN {
			return invalid()
		}
		if t.Async && t.Kind != "image" {
			return invalid()
		}
		switch t.Kind {
		case "image":
			if t.TaskID != "" || (t.Endpoint != "/v1/images/generations" && t.Endpoint != "/v1/images/edits") {
				return invalid()
			}
		case "video":
			if t.Endpoint != "/v1/videos" || t.RequestedN != 1 || !videoIDPattern.MatchString(t.TaskID) || tasks[t.TaskID] {
				return invalid()
			}
			tasks[t.TaskID] = true
		default:
			return invalid()
		}
		seenFiles := map[string]bool{}
		for _, file := range t.OutputFiles {
			if !fileIDPattern.MatchString(file) || seenFiles[file] {
				return invalid()
			}
			seenFiles[file] = true
		}
		for _, ref := range t.References {
			if !creativeOwnerPattern.MatchString(ref.SHA256) || (ref.FileID != "" && !fileIDPattern.MatchString(ref.FileID)) || (ref.Mime != "image/png" && ref.Mime != "image/jpeg" && ref.Mime != "image/gif" && ref.Mime != "image/webp") {
				return invalid()
			}
		}
		switch t.State {
		case "reserved", "running", "unknown":
			if c.Pending != id || t.Revision != c.Revision || c.Confirmed != t.Revision-1 {
				return invalid()
			}
			if t.State == "reserved" && (t.MessageID != "" || len(t.OutputFiles) != 0 || t.Progress != 0) {
				return invalid()
			}
		case "completed":
			if t.MessageID == "" || len(t.OutputFiles) == 0 || t.Progress != 100 || t.CompletedAt <= 0 || t.ErrorCode != "" {
				return invalid()
			}
		case "failed":
			if t.CompletedAt <= 0 || t.ErrorCode == "" {
				return invalid()
			}
		default:
			return invalid()
		}
		if byRevision[c.ID][t.Revision] != nil {
			return invalid()
		}
		byRevision[c.ID][t.Revision] = t
	}
	for id, c := range state.Conversations {
		var last string
		var confirmed int64
		for revision := int64(1); revision <= c.Revision; revision++ {
			t := byRevision[id][revision]
			if t == nil || t.PreviousMessage != last {
				return invalid()
			}
			if t.MessageID != "" {
				last = t.MessageID
			}
			if t.State == "completed" || t.State == "failed" {
				confirmed = revision
			}
		}
		if confirmed != c.Confirmed || last != c.LastMessage || (c.Pending == "" && c.Confirmed != c.Revision) {
			return invalid()
		}
		if c.Pending != "" {
			t := state.Turns[c.Pending]
			if t == nil || t.Conversation != id || (t.State != "reserved" && t.State != "running" && t.State != "unknown") {
				return invalid()
			}
		}
	}
	indexed := map[string]bool{}
	for key, index := range state.Idempotency {
		if !creativeOwnerPattern.MatchString(key) || index.Fingerprint == "" || indexed[index.Resource] {
			return invalid()
		}
		if t := state.Turns[index.Resource]; t != nil {
			if index.Fingerprint != t.Fingerprint {
				return invalid()
			}
		} else if state.Conversations[index.Resource] == nil {
			return invalid()
		}
		indexed[index.Resource] = true
	}
	if len(indexed) != len(state.Conversations)+len(state.Turns) {
		return invalid()
	}
	return nil
}

func (s *creativeStore) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		unlockCreativeStore(s.lock)
	}
}
func (s *creativeStore) persist(state creativeState) error {
	if s.persistFault != nil {
		if err := s.persistFault("before_write"); err != nil {
			return err
		}
	}
	data, err := json.Marshal(state)
	if err != nil || len(data) > 32<<20 {
		return errors.New("creative state too large")
	}
	f, err := os.CreateTemp(s.root, ".creative-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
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
	if err = os.Rename(name, filepath.Join(s.root, "state.json")); err != nil {
		return err
	}
	if s.persistFault != nil {
		if err := s.persistFault("after_rename"); err != nil {
			return err
		}
	}
	return syncCreativeDirectory(s.root)
}
func (s *creativeStore) needsReload() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || s.poisoned
}
func (s *creativeStore) update(fn func(*creativeState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("creative store closed")
	}
	if s.poisoned {
		return errors.New("creative store requires reload")
	}
	encoded, _ := json.Marshal(s.state)
	var next creativeState
	if json.Unmarshal(encoded, &next) != nil {
		return errors.New("creative state copy failed")
	}
	if err := fn(&next); err != nil {
		return err
	}
	if err := s.persist(next); err != nil {
		// Rename may have succeeded before a directory sync failed. Neither
		// the old memory nor the proposed state is an authoritative outcome;
		// block every later write until a new writer reloads the disk state.
		s.poisoned = true
		return err
	}
	s.state = next
	return nil
}
func (s *creativeStore) conversation(owner, id string) *creativeConversation {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.state.Conversations[id]
	if c == nil || c.Owner != owner {
		return nil
	}
	copy := *c
	return &copy
}
func (s *creativeStore) turn(owner, id string) *creativeTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.state.Turns[id]
	if t == nil || t.Owner != owner {
		return nil
	}
	copy := *t
	copy.OutputFiles = append([]string(nil), t.OutputFiles...)
	copy.References = append([]creativeRef(nil), t.References...)
	return &copy
}
func (s *creativeStore) video(id string) *creativeTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.state.Turns {
		if t != nil && t.TaskID == id {
			copy := *t
			return &copy
		}
	}
	return nil
}
func (s *creativeStore) conversations(owner string) []*creativeConversation {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*creativeConversation{}
	for _, c := range s.state.Conversations {
		if c != nil && c.Owner == owner {
			copy := *c
			out = append(out, &copy)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt || out[i].CreatedAt == out[j].CreatedAt && out[i].ID < out[j].ID
	})
	return out
}
func (s *creativeStore) existing(owner, key, fp string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.state.Idempotency[idempotencyHash(owner, key)]
	if !ok {
		return "", nil
	}
	if item.Fingerprint != fp {
		return "", &mediaInputError{409, "idempotency_conflict"}
	}
	return item.Resource, nil
}
func (s *creativeStore) hasKey(owner, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.state.Idempotency[idempotencyHash(owner, key)]
	return ok
}

func (s *creativeStore) operationByKey(owner, cid, key string) *creativeTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	index, ok := s.state.Idempotency[idempotencyHash(owner, key)]
	if !ok {
		return nil
	}
	op := s.state.Turns[index.Resource]
	if op == nil || op.Owner != owner || op.Conversation != cid {
		return nil
	}
	copy := *op
	copy.OutputFiles = append([]string(nil), op.OutputFiles...)
	return &copy
}

func (s *creativeStore) create(owner, binding, client, chat, title, key, fp string) (*creativeConversation, error) {
	var result *creativeConversation
	err := s.update(func(state *creativeState) error {
		index := idempotencyHash(owner, key)
		if old, ok := state.Idempotency[index]; ok {
			if old.Fingerprint != fp {
				return &mediaInputError{409, "idempotency_conflict"}
			}
			c := state.Conversations[old.Resource]
			if c == nil || c.Owner != owner {
				return errors.New("creative index invalid")
			}
			copy := *c
			result = &copy
			return nil
		}
		for _, c := range state.Conversations {
			if c != nil && c.Owner == owner && c.ClientID == client && c.ClientChatID == chat {
				return &mediaInputError{409, "project_identity_exists"}
			}
		}
		if len(state.Conversations) >= 10000 {
			return &mediaInputError{429, "creative_store_capacity"}
		}
		c := &creativeConversation{ID: "mcv-" + randomID(), Owner: owner, UpstreamBinding: binding, NativeSID: creativeUUID(), ClientID: client, ClientChatID: chat, Title: title, CreatedAt: time.Now().Unix()}
		state.Conversations[c.ID] = c
		state.Idempotency[index] = creativeIndex{c.ID, fp}
		copy := *c
		result = &copy
		return nil
	})
	return result, err
}

func (s *creativeStore) reserve(owner, cid, binding, key, fp, endpoint, kind string, expected int64, refs []creativeRef, requestedN int) (*creativeTurn, error) {
	return s.reserveWithAsync(owner, cid, binding, key, fp, endpoint, kind, expected, refs, requestedN, false)
}

func (s *creativeStore) reserveWithAsync(owner, cid, binding, key, fp, endpoint, kind string, expected int64, refs []creativeRef, requestedN int, async bool, billingTasks ...string) (*creativeTurn, error) {
	billingTask := ""
	if len(billingTasks) > 0 {
		billingTask = billingTasks[0]
	}
	if len(billingTasks) > 1 || !validBillingTask(billingTask) {
		return nil, inputError("invalid_billing_task")
	}
	if requestedN < 1 || requestedN > 4 || kind == "video" && requestedN != 1 {
		return nil, &mediaInputError{400, "invalid_output_limit"}
	}
	if async && kind != "image" {
		return nil, &mediaInputError{400, "unsupported_async_operation"}
	}
	var result *creativeTurn
	err := s.update(func(state *creativeState) error {
		index := idempotencyHash(owner, key)
		if old, ok := state.Idempotency[index]; ok {
			if old.Fingerprint != fp {
				return &mediaInputError{409, "idempotency_conflict"}
			}
			t := state.Turns[old.Resource]
			if t == nil || t.Owner != owner || t.BillingTaskID != billingTask {
				return &mediaInputError{409, "idempotency_conflict"}
			}
			copy := *t
			result = &copy
			return nil
		}
		c := state.Conversations[cid]
		if c == nil || c.Owner != owner {
			return &mediaInputError{404, "conversation_not_found"}
		}
		if c.UpstreamBinding != binding {
			return &mediaInputError{409, "upstream_workspace_changed"}
		}
		if c.Pending != "" {
			return &mediaInputError{409, "conversation_operation_pending"}
		}
		if c.Revision != expected {
			return &mediaInputError{409, "conversation_revision_conflict"}
		}
		if len(state.Turns) >= 100000 {
			return &mediaInputError{429, "creative_store_capacity"}
		}
		c.Revision++
		t := &creativeTurn{ID: "mtu-" + randomID(), Owner: owner, Conversation: cid, UpstreamBinding: binding, Fingerprint: fp, BillingTaskID: billingTask, Endpoint: endpoint, Kind: kind, RequestedN: requestedN, Async: async, State: "reserved", Revision: c.Revision, PreviousMessage: c.LastMessage, References: refs, CreatedAt: time.Now().Unix()}
		if kind == "video" {
			t.TaskID = "video-" + randomID()
		}
		c.Pending = t.ID
		state.Turns[t.ID] = t
		state.Idempotency[index] = creativeIndex{t.ID, fp}
		copy := *t
		result = &copy
		return nil
	})
	return result, err
}
func (s *creativeStore) accepted(owner, id, message string) error {
	return s.update(func(state *creativeState) error {
		t := state.Turns[id]
		if t == nil || t.Owner != owner || message == "" {
			return errors.New("creative ACK invalid")
		}
		c := state.Conversations[t.Conversation]
		if c == nil || c.Pending != id || c.Revision != t.Revision || t.State != "running" || !creativeMessageID(message) {
			return errors.New("creative ACK is not for the active turn")
		}
		if t.MessageID != "" && t.MessageID != message {
			return errors.New("creative ACK changed")
		}
		t.MessageID = message
		c.LastMessage = message
		return nil
	})
}
func (s *creativeStore) running(owner, id string, recovering bool) error {
	return s.update(func(state *creativeState) error {
		t := state.Turns[id]
		if t == nil || t.Owner != owner {
			return errors.New("creative turn missing")
		}
		c := state.Conversations[t.Conversation]
		want := "reserved"
		if recovering {
			want = "unknown"
		}
		if t.State != want || c == nil || c.Pending != id || c.Revision != t.Revision {
			return &mediaInputError{409, "creative_operation_state_changed"}
		}
		t.State = "running"
		t.ErrorCode = ""
		return nil
	})
}
func (s *creativeStore) progress(owner, id string, percent int) error {
	return s.update(func(state *creativeState) error {
		t := state.Turns[id]
		if t == nil || t.Owner != owner {
			return errors.New("creative turn missing")
		}
		if percent > t.Progress && t.State == "running" {
			t.Progress = min(99, max(0, percent))
		}
		return nil
	})
}
func (s *creativeStore) finish(owner, id, status, code string, files []string) error {
	return s.update(func(state *creativeState) error {
		t := state.Turns[id]
		if t == nil || t.Owner != owner {
			return errors.New("creative turn missing")
		}
		c := state.Conversations[t.Conversation]
		if c == nil || c.Pending != id || c.Revision != t.Revision || t.State != "running" {
			return errors.New("creative turn is no longer active")
		}
		if status != "unknown" && status != "completed" && status != "failed" {
			return errors.New("creative terminal state invalid")
		}
		t.State = status
		t.ErrorCode = code
		t.OutputFiles = append([]string(nil), files...)
		if status == "completed" || status == "failed" {
			t.CompletedAt = time.Now().Unix()
			if status == "completed" {
				t.Progress = 100
			}
			c.Pending = ""
			c.Confirmed = t.Revision
		}
		return nil
	})
}
