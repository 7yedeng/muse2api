package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

type recoverCreativeClient interface {
	RecoverMediaTurn(context.Context, *muse.Account, string, string, string, time.Duration) ([]muse.Media, error)
}

// SDK connection IDs are process-local and rotate on every restored login.
// Native projects bind to the fresh authenticated workspace, never that ID,
// an email claim, or a verification flag from an imported snapshot. The
// selected SID and previous user ACK are also checked before every new prompt.
func creativeWorkspaceBinding(result *login.Result) string {
	if result == nil || result.SessionStatus != "assigned" || !creativeMessageID(result.WorkspaceID) {
		return ""
	}
	hash := sha256.Sum256([]byte("muse-authenticated-workspace-v1\x00" + result.WorkspaceID))
	return "muse-workspace-" + hex.EncodeToString(hash[:])
}

func (g *gateway) creativeBindingFor(account *muse.Account) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if account == nil || g.account == nil || g.account.ID != account.ID {
		return ""
	}
	return g.creativeBindingID
}

func (g *gateway) creativeWorkspaceFor(account *muse.Account) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if account == nil || g.account == nil || g.account.ID != account.ID {
		return ""
	}
	return g.creativeWorkspaceID
}

func creativeUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("secure random unavailable")
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
func (g *gateway) initCreative() error {
	g.creativeMu.Lock()
	defer g.creativeMu.Unlock()
	if g.creativeValue != nil {
		if !g.creativeValue.needsReload() {
			return nil
		}
		g.mu.Lock()
		busy := g.busy
		g.mu.Unlock()
		if busy {
			return errors.New("creative store requires recovery after active dispatch")
		}
		g.creativeValue.close()
		// Keep a non-nil, closed handle while reopening. Requests that passed
		// initialization before this reload must fail closed, not dereference nil.
	}
	if g.media == nil {
		return errors.New("creative media unavailable")
	}
	s, err := openCreativeStore(filepath.Join(g.media.root, "creative"))
	if err != nil {
		return err
	}
	g.creativeValue = s
	context.AfterFunc(g.ctx, s.close)
	return nil
}

func (g *gateway) creativeState() *creativeStore {
	g.creativeMu.Lock()
	defer g.creativeMu.Unlock()
	return g.creativeValue
}

func (g *gateway) creativeHasKey(owner, key string) bool {
	store := g.creativeState()
	return store != nil && store.hasKey(owner, key)
}
func creativeError(w http.ResponseWriter, err error) {
	var input *mediaInputError
	if errors.As(err, &input) {
		writeError(w, input.status, input.code, "Creative request rejected; inspect the original operation before retrying.")
		return
	}
	writeError(w, 503, "creative_store_unavailable", "Creative state could not be confirmed; no automatic retry was made.")
}
func creativeKey(r *http.Request) (string, error) {
	v := r.Header.Get("Idempotency-Key")
	if len(r.Header.Values("Idempotency-Key")) != 1 || len(v) < 1 || len(v) > 256 {
		return "", &mediaInputError{400, "turn_identity_required"}
	}
	for _, c := range v {
		if c < 33 || c > 126 {
			return "", &mediaInputError{400, "invalid_idempotency_key"}
		}
	}
	return v, nil
}
func creativeToken(v string, maxLen int) bool {
	if len(v) == 0 || len(v) > maxLen {
		return false
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_.:-", c)) {
			return false
		}
	}
	return true
}
func creativeSingleHeader(r *http.Request, name string) bool { return len(r.Header.Values(name)) <= 1 }

func (g *gateway) creativeRoutes(w http.ResponseWriter, r *http.Request) bool {
	native := strings.HasPrefix(r.URL.Path, "/v1/muse/")
	bound := r.Header.Get("X-Muse-Conversation-Id") != ""
	videoLookup := r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/videos/")
	legacyCreate := r.Method == http.MethodPost && (strings.HasPrefix(r.URL.Path, "/v1/images/") || r.URL.Path == "/v1/videos")
	stateExists := false
	if g.media != nil {
		_, err := os.Stat(filepath.Join(g.media.root, "creative", "state.json"))
		stateExists = err == nil
	}
	if !native && !bound && !((videoLookup || legacyCreate) && stateExists) {
		return false
	}
	if !g.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, 401, "invalid_api_key", "A valid gateway key is required.")
		return true
	}
	w.Header().Set("X-Should-Retry", "false")
	if !creativeOwnerPattern.MatchString(r.Header.Get("X-Muse-Owner")) || len(r.Header.Values("X-Muse-Owner")) != 1 {
		if !native && !bound {
			return false
		}
		writeError(w, 403, "trusted_owner_required", "Creative sessions require an authenticated relay owner.")
		return true
	}
	if r.URL.RawQuery != "" || !creativeSingleHeader(r, "X-Muse-Conversation-Id") || !creativeSingleHeader(r, "X-Muse-Expected-Revision") {
		writeError(w, 400, "unsupported_request", "Use documented paths and single-value headers.")
		return true
	}
	if err := g.initCreative(); err != nil {
		creativeError(w, err)
		return true
	}
	owner := ownerHash(r)
	if bound {
		cid := r.Header.Get("X-Muse-Conversation-Id")
		if !conversationPattern.MatchString(cid) {
			writeError(w, 400, "invalid_conversation_id", "Use a server-issued creative conversation.")
			return true
		}
		if g.creativeState().conversation(owner, cid) == nil {
			writeError(w, 404, "not_found", "Conversation not found.")
			return true
		}
	}
	if bound && (r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || strings.HasPrefix(r.URL.Path, "/v1/files/")) || r.Method == http.MethodPost && r.URL.Path == "/v1/files") {
		return false
	}
	if videoLookup {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 3 {
			return false
		}
		op := g.creativeState().video(parts[2])
		if op == nil {
			return false
		}
		if op.Owner != owner {
			writeError(w, 404, "not_found", "Resource not found.")
			return true
		}
		if len(parts) == 4 && parts[3] == "content" {
			if op.State != "completed" || len(op.OutputFiles) != 1 {
				writeError(w, 409, "video_not_ready", "The original operation is not complete.")
				return true
			}
			record := g.media.getFile(op.OutputFiles[0], owner)
			if record == nil {
				writeError(w, 404, "media_file_missing", "Original media is unavailable.")
				return true
			}
			g.media.serveFile(w, r, record)
			return true
		}
		if len(parts) != 3 {
			writeError(w, 404, "not_found", "Resource not found.")
			return true
		}
		g.creativeHeaders(w, op)
		writeJSON(w, 200, g.creativeVideo(op))
		return true
	}
	if legacyCreate && !bound {
		if key := r.Header.Get("Idempotency-Key"); key != "" && g.creativeState().hasKey(owner, key) {
			writeError(w, 409, "bound_operation_requires_context", "This operation belongs to a creative session; query its original turn.")
			return true
		}
		return false
	}
	if native {
		g.serveCreativeAPI(w, r, owner)
		return true
	}
	if r.Method != http.MethodPost || !(r.URL.Path == "/v1/images/generations" || r.URL.Path == "/v1/images/edits" || r.URL.Path == "/v1/videos") {
		writeError(w, 400, "creative_endpoint_unsupported", "This protocol version binds media creation endpoints only.")
		return true
	}
	if r.Header.Get("X-Muse-Task") != "" {
		writeError(w, 400, "creative_task_unsupported", "Auxiliary tasks must not append to creative sessions.")
		return true
	}
	g.createCreativeMedia(w, r, owner)
	return true
}

func (g *gateway) serveCreativeAPI(w http.ResponseWriter, r *http.Request, owner string) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if r.URL.Path == "/v1/muse/capabilities" {
		if !method(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, 200, map[string]any{"object": "muse.capabilities", "protocol_version": creativeProtocol, "native_conversations": true, "media_operations": true, "operation_lookup": true, "bound_chat": false, "input_mode": "delta", "native_recovery": true, "async_images": true, "media_output_contract": true})
		return
	}
	if r.URL.Path == "/v1/muse/conversations" {
		if r.Method == http.MethodGet {
			data := []any{}
			for _, c := range g.creativeState().conversations(owner) {
				data = append(data, creativeConversationObject(c))
			}
			writeJSON(w, 200, map[string]any{"object": "list", "data": data})
			return
		}
		if !method(w, r, http.MethodPost) {
			return
		}
		key, err := creativeKey(r)
		if err != nil {
			creativeError(w, err)
			return
		}
		var input struct {
			ClientID     string `json:"client_id"`
			ClientChatID string `json:"client_chat_id"`
			Title        string `json:"title"`
			Mode         string `json:"mode"`
			InputMode    string `json:"input_mode"`
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
		if err != nil {
			writeError(w, 400, "unsupported_request", "Invalid conversation input.")
			return
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF || !creativeToken(input.ClientID, 128) || !creativeToken(input.ClientChatID, 128) || len(input.Title) > 512 || input.Mode != "native" || input.InputMode != "delta" {
			writeError(w, 400, "unsupported_request", "Use client_id, client_chat_id, title, native mode and delta input_mode.")
			return
		}
		g.mu.Lock()
		account := g.account
		principal := g.creativeBindingID
		g.mu.Unlock()
		if account == nil {
			writeError(w, 503, "upstream_auth_required", "Restore the authorized upstream account.")
			return
		}
		if principal == "" {
			writeError(w, 503, "upstream_identity_unverified", "Restore a validated upstream workspace before binding a project.")
			return
		}
		g.media.mu.Lock()
		old := g.media.idempotency[idempotencyHash(owner, key)]
		if old != "" {
			g.media.mu.Unlock()
			writeError(w, 409, "legacy_operation_conflict", "The operation identity is already reserved.")
			return
		}
		c, err := g.creativeState().create(owner, principal, input.ClientID, input.ClientChatID, input.Title, key, creativeDigest(struct {
			Kind  string
			Input any
		}{"conversation", input}))
		g.media.mu.Unlock()
		if err != nil {
			creativeError(w, err)
			return
		}
		writeJSON(w, 201, creativeConversationObject(c))
		return
	}
	if len(parts) == 5 && parts[2] == "conversations" && conversationPattern.MatchString(parts[3]) && parts[4] == "operation" {
		if !method(w, r, http.MethodGet) {
			return
		}
		if g.creativeState().conversation(owner, parts[3]) == nil {
			writeError(w, 404, "not_found", "Conversation not found.")
			return
		}
		key, err := creativeKey(r)
		if err != nil {
			creativeError(w, err)
			return
		}
		op := g.creativeState().operationByKey(owner, parts[3], key)
		if op == nil {
			writeError(w, 404, "not_found", "Original operation not found; no creation was submitted by this lookup.")
			return
		}
		g.creativeHeaders(w, op)
		writeJSON(w, 200, g.creativeTurnObject(op))
		return
	}
	if len(parts) == 4 && parts[2] == "conversations" && conversationPattern.MatchString(parts[3]) {
		if !method(w, r, http.MethodGet) {
			return
		}
		c := g.creativeState().conversation(owner, parts[3])
		if c == nil {
			writeError(w, 404, "not_found", "Conversation not found.")
			return
		}
		writeJSON(w, 200, creativeConversationObject(c))
		return
	}
	if (len(parts) == 4 || len(parts) == 5) && parts[2] == "turns" && turnPattern.MatchString(parts[3]) {
		op := g.creativeState().turn(owner, parts[3])
		if op == nil {
			writeError(w, 404, "not_found", "Turn not found.")
			return
		}
		if len(parts) == 5 && parts[4] == "recover" {
			if !method(w, r, http.MethodPost) {
				return
			}
			g.recoverCreative(w, r, op)
			return
		}
		if len(parts) != 4 || !method(w, r, http.MethodGet) {
			return
		}
		g.creativeHeaders(w, op)
		writeJSON(w, 200, g.creativeTurnObject(op))
		return
	}
	writeError(w, 404, "not_found", "Creative resource not found.")
}

func creativeConversationObject(c *creativeConversation) map[string]any {
	state := "ready"
	if c.Revision == 0 {
		state = "pending_first_turn"
	}
	if c.Pending != "" {
		state = "blocked"
	}
	return map[string]any{"id": c.ID, "object": "muse.conversation", "title": c.Title, "client_id": c.ClientID, "client_chat_id": c.ClientChatID, "mode": "native", "input_mode": "delta", "revision": c.Revision, "confirmed_revision": c.Confirmed, "state": state, "pending_turn_id": c.Pending, "created_at": c.CreatedAt}
}
func (g *gateway) creativeMeta(op *creativeTurn) map[string]any {
	c := g.creativeState().conversation(op.Owner, op.Conversation)
	confirmed := int64(0)
	if c != nil {
		// A turn envelope describes that immutable reservation, not a newer
		// turn. Current conversation versions are available on the resource.
		confirmed = min(c.Confirmed, op.Revision)
	}
	out := map[string]any{"conversation_id": op.Conversation, "turn_id": op.ID, "revision": op.Revision, "confirmed_revision": confirmed, "state": op.State}
	if op.Async {
		out["async"] = true
	}
	return out
}
func (g *gateway) creativeHeaders(w http.ResponseWriter, op *creativeTurn) {
	m := g.creativeMeta(op)
	w.Header().Set("X-Muse-Conversation-Id", op.Conversation)
	w.Header().Set("X-Muse-Turn-Id", op.ID)
	w.Header().Set("X-Muse-Revision", strconv.FormatInt(op.Revision, 10))
	w.Header().Set("X-Muse-Confirmed-Revision", fmt.Sprint(m["confirmed_revision"]))
	w.Header().Set("X-Muse-Turn-State", op.State)
}
func (g *gateway) creativeVideo(op *creativeTurn) map[string]any {
	status := op.State
	if status == "reserved" {
		status = "queued"
	}
	if status == "running" {
		status = "in_progress"
	}
	out := map[string]any{"id": op.TaskID, "object": "video", "model": "muse-video", "state": op.State, "status": status, "progress": op.Progress, "created_at": op.CreatedAt, "muse": g.creativeMeta(op)}
	if op.State == "completed" && len(op.OutputFiles) == 1 {
		out["file_id"] = op.OutputFiles[0]
		out["download_url"] = "/v1/videos/" + op.TaskID + "/content"
	}
	if op.ErrorCode != "" {
		out["error"] = map[string]string{"code": op.ErrorCode, "message": creativeErrorMessage(op.ErrorCode, "Inspect the original creative turn; do not replay generation.")}
	}
	g.annotateMediaContract(out, op)
	return out
}
func (g *gateway) creativeImage(op *creativeTurn, format string) (map[string]any, error) {
	data := []any{}
	for _, id := range op.OutputFiles {
		record := g.media.getFile(id, op.Owner)
		if record == nil {
			return nil, errors.New("creative output missing")
		}
		item := map[string]any{"file_id": id}
		if format == "b64_json" {
			path, err := g.media.filePath(record)
			if err != nil {
				return nil, err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			if len(raw) > 64<<20 {
				return nil, errors.New("creative output too large")
			}
			item["b64_json"] = base64.StdEncoding.EncodeToString(raw)
		} else {
			item["url"] = "/v1/files/" + id + "/content"
		}
		data = append(data, item)
	}
	return map[string]any{"created": op.CreatedAt, "data": data, "muse": g.creativeMeta(op)}, nil
}
func (g *gateway) creativeTurnObject(op *creativeTurn) map[string]any {
	out := map[string]any{"id": op.ID, "object": "muse.turn", "kind": op.Kind, "state": op.State, "muse": g.creativeMeta(op), "created_at": op.CreatedAt, "progress": op.Progress, "references": op.References}
	if op.Async {
		out["async"] = true
	}
	if op.ErrorCode != "" {
		out["error"] = map[string]string{"code": op.ErrorCode, "message": creativeErrorMessage(op.ErrorCode, "Inspect this original operation; no new creation was submitted.")}
	}
	if op.TaskID != "" {
		out["resource_id"] = op.TaskID
		out["result"] = g.creativeVideo(op)
	} else if op.State == "completed" {
		if result, err := g.creativeImage(op, "url"); err == nil {
			out["result"] = result
		}
	}
	g.annotateMediaContract(out, op)
	return out
}

func (g *gateway) annotateMediaContract(out map[string]any, op *creativeTurn) {
	out["output_contract"] = creativeOutputContract(op)
	out["progress_stage"] = adapterProgressStage(op.Progress)
	if op != nil && op.ErrorCode == "media_type_mismatch" {
		if observed := g.observedMedia(op); len(observed) > 0 {
			out["observed_media"] = observed
		}
	}
}

func (g *gateway) observedMedia(op *creativeTurn) []map[string]any {
	if op == nil || g.media == nil {
		return nil
	}
	observed := make([]map[string]any, 0, len(op.OutputFiles))
	for _, id := range op.OutputFiles {
		record := g.media.getFile(id, op.Owner)
		if record == nil {
			continue
		}
		kind := observedKindCategory([]muse.Media{{Mime: record.Mime}})
		if kind == "" {
			continue
		}
		item := map[string]any{"file_id": id, "kind": kind, "mime": record.Mime, "url": "/v1/files/" + id + "/content"}
		if record.Width > 0 {
			item["width"] = record.Width
		}
		if record.Height > 0 {
			item["height"] = record.Height
		}
		if record.Seconds > 0 {
			item["seconds"] = record.Seconds
		}
		observed = append(observed, item)
	}
	return observed
}

func (g *gateway) createCreativeMedia(w http.ResponseWriter, r *http.Request, owner string) {
	cid := r.Header.Get("X-Muse-Conversation-Id")
	if !conversationPattern.MatchString(cid) {
		writeError(w, 400, "invalid_conversation_id", "Use a server-issued creative conversation.")
		return
	}
	c := g.creativeState().conversation(owner, cid)
	if c == nil {
		writeError(w, 404, "not_found", "Conversation not found.")
		return
	}
	key, err := creativeKey(r)
	if err != nil {
		creativeError(w, err)
		return
	}
	expected, err := strconv.ParseInt(r.Header.Get("X-Muse-Expected-Revision"), 10, 64)
	if err != nil || expected < 0 {
		writeError(w, 400, "expected_revision_required", "Use the saved expected revision for this operation.")
		return
	}
	kind := "image"
	if r.URL.Path == "/v1/videos" {
		kind = "video"
	}
	input, err := parseMediaInput(w, r, kind)
	if err != nil {
		mediaError(w, err)
		return
	}
	if r.URL.Path == "/v1/images/edits" && len(input.Refs) == 0 {
		mediaError(w, inputError("reference_image_required"))
		return
	}
	// Key lookup precedes reference fetching and revision checks: a replay can
	// retrieve its original result without depending on a mutable remote URL.
	fp := creativeDigest(struct {
		CID, Endpoint, Input string
		Revision             int64
	}{cid, r.URL.Path, mediaFingerprint(input), expected})
	existing, err := g.creativeState().existing(owner, key, fp)
	if err != nil {
		creativeError(w, err)
		return
	}
	if existing != "" {
		op := g.creativeState().turn(owner, existing)
		if op == nil {
			creativeError(w, &mediaInputError{409, "idempotency_conflict"})
			return
		}
		g.writeCreativeImageAdmission(w, op, input.ResponseFormat, false)
		return
	}
	g.media.mu.Lock()
	legacy := g.media.idempotency[idempotencyHash(owner, key)]
	g.media.mu.Unlock()
	if legacy != "" {
		writeError(w, 409, "legacy_operation_conflict", "An original legacy operation already owns this identity.")
		return
	}
	refs, err := g.media.resolveReferences(r.Context(), owner, input.Refs)
	if err != nil {
		mediaError(w, err)
		return
	}
	referenceInfo := make([]creativeRef, 0, len(refs))
	for i, ref := range refs {
		digest := sha256.Sum256(ref.Data)
		meta := creativeRef{SHA256: hex.EncodeToString(digest[:]), Mime: ref.Mime}
		if fileIDPattern.MatchString(input.Refs[i].Value) {
			meta.FileID = input.Refs[i].Value
		}
		referenceInfo = append(referenceInfo, meta)
	}
	account, err := g.acquireMedia()
	if err != nil {
		mediaError(w, err)
		return
	}
	principal := g.creativeBindingFor(account)
	if principal == "" {
		g.releaseMedia()
		writeError(w, 503, "upstream_identity_unverified", "Restore the original authenticated workspace before appending a project turn.")
		return
	}
	// The first cross-ledger check can be stale after reference fetching.
	g.media.mu.Lock()
	legacy = g.media.idempotency[idempotencyHash(owner, key)]
	g.media.mu.Unlock()
	if legacy != "" {
		g.releaseMedia()
		writeError(w, 409, "legacy_operation_conflict", "The original legacy operation owns this identity.")
		return
	}
	op, err := g.creativeState().reserveWithAsync(owner, cid, principal, key, fp, r.URL.Path, kind, expected, referenceInfo, max(1, input.N), input.Async)
	if err != nil {
		g.releaseMedia()
		creativeError(w, err)
		return
	}
	// A concurrent identical reservation is not a second dispatch.
	if op.State != "reserved" {
		g.releaseMedia()
		g.writeCreativeImageAdmission(w, op, input.ResponseFormat, false)
		return
	}
	if err = g.creativeState().running(owner, op.ID, false); err != nil {
		g.releaseMedia()
		creativeError(w, err)
		return
	}
	op = g.creativeState().turn(owner, op.ID)
	if kind == "video" {
		go g.runCreative(op, account, input, refs, false)
		g.writeCreativeCreation(w, op, "url", true)
		return
	}
	if input.Async {
		go g.runCreative(op, account, input, refs, false)
		g.writeCreativeImageAdmission(w, op, input.ResponseFormat, true)
		return
	}
	g.runCreative(op, account, input, refs, false)
	op = g.creativeState().turn(owner, op.ID)
	g.writeCreativeCreation(w, op, input.ResponseFormat, true)
}

func (g *gateway) writeCreativeImageAdmission(w http.ResponseWriter, op *creativeTurn, format string, fresh bool) {
	if op.Async && op.Kind == "image" && (op.State == "reserved" || op.State == "running") {
		g.creativeHeaders(w, op)
		writeJSON(w, 202, g.creativeTurnObject(op))
		return
	}
	g.writeCreativeCreation(w, op, format, fresh)
}

func (g *gateway) writeCreativeCreation(w http.ResponseWriter, op *creativeTurn, format string, fresh bool) {
	g.creativeHeaders(w, op)
	if op.TaskID != "" {
		status := 200
		if fresh {
			status = 202
		}
		writeJSON(w, status, g.creativeVideo(op))
		return
	}
	if op.State != "completed" {
		status := 409
		if op.State == "failed" {
			status = 503
		}
		code := "creative_operation_" + op.State
		if op.State == "failed" && op.ErrorCode != "" {
			code = op.ErrorCode
		}
		message := "Query the original creative turn; no automatic replay is allowed."
		if op.ErrorCode == "media_type_mismatch" {
			message = mediaTypeMismatchMessage
		}
		out := errorValue(code, message)
		out["muse"] = g.creativeMeta(op)
		out["output_contract"] = creativeOutputContract(op)
		if observed := g.observedMedia(op); len(observed) > 0 && op.ErrorCode == "media_type_mismatch" {
			out["observed_media"] = observed
		}
		writeJSON(w, status, out)
		return
	}
	result, err := g.creativeImage(op, format)
	if err != nil {
		writeError(w, 503, "creative_output_unavailable", "The original output is unavailable; do not regenerate.")
		return
	}
	writeJSON(w, 200, result)
}

func (g *gateway) runCreative(op *creativeTurn, account *muse.Account, input mediaInput, refs []muse.RefImage, recovering bool) {
	started := time.Now()
	defer g.releaseMedia()
	ctx, cancel := context.WithTimeout(g.ctx, 12*time.Minute)
	defer cancel()
	var outputs []muse.Media
	var err error
	expectedWorkspace := g.creativeWorkspaceFor(account)
	if recovering {
		client, ok := g.client.(recoverCreativeClient)
		if !ok {
			err = &muse.NoRetry{Err: errors.New("native recovery unavailable")}
		} else {
			ctx = muse.WithTurn(ctx, muse.TurnOptions{ExpectedWorkspaceID: expectedWorkspace})
			outputs, err = client.RecoverMediaTurn(ctx, account, g.creativeState().conversation(op.Owner, op.Conversation).NativeSID, op.MessageID, op.Kind, 10*time.Minute)
		}
	} else {
		c := g.creativeState().conversation(op.Owner, op.Conversation)
		ctx = muse.WithTurn(ctx, muse.TurnOptions{SessionID: c.NativeSID, ExpectedWorkspaceID: expectedWorkspace, PreviousMessageID: op.PreviousMessage, OnAccepted: func(id string) error { return g.creativeState().accepted(op.Owner, op.ID, id) }})
		prompt := mediaIntentPrompt(input.Prompt, op.Kind, max(1, input.N), len(refs))
		outputs, err = g.media.generator.Generate(ctx, account, muse.GenRequest{Kind: op.Kind, Prompt: prompt, Refs: refs, N: max(1, input.N), OnProgress: func(percent int) { _ = g.creativeState().progress(op.Owner, op.ID, percent) }})
	}
	outputs, err = absorbMediaTypeMismatch(outputs, err)
	if err != nil {
		g.mediaAuthError(err)
		status, code, _ := classifyError(err)
		state := "failed"
		var unknown *muse.NoRetry
		if (recovering && muse.KindOf(err) != muse.KindRefusal) || errors.As(err, &unknown) || status == 409 {
			state = "unknown"
		}
		if errors.Is(err, muse.ErrWorkspaceChanged) {
			code = "upstream_workspace_changed"
			if !recovering {
				state = "failed" // SDK checked before any new prompt was sent.
			}
		}
		logCreativeFailure(op, recovering, time.Since(started), state, code, "sdk_error", "", err)
		_ = g.creativeState().finish(op.Owner, op.ID, state, code, nil)
		return
	}
	ids := []string{}
	// Recovery and first dispatch share this selection. Requested-kind files
	// still win. A settled turn with only another image or video type is a
	// confirmed mismatch, not an unknown delivery.
	chosen, mismatch := selectContractMedia(op.Kind, outputs)
	limit := max(1, op.RequestedN)
	if op.Kind == "video" {
		limit = 1
	}
	chosen = limitMedia(chosen, limit)
	for _, output := range chosen {
		record, e := g.media.registerOutput(op.Owner, output)
		if e != nil {
			err = e
			break
		}
		ids = append(ids, record.ID)
	}
	// Successful generation without a persisted ACK is not safe to append after.
	current := g.creativeState().turn(op.Owner, op.ID)
	if err != nil || len(ids) == 0 || current == nil || current.MessageID == "" {
		reason := "media_output_missing"
		switch {
		case err != nil:
			reason = "output_registration_failed"
		case len(ids) == 0 && len(outputs) > 0:
			reason = "matching_media_missing"
		case current == nil:
			reason = "turn_state_missing"
		case current.MessageID == "":
			reason = "accepted_message_missing"
		}
		logCreativeFailure(op, recovering, time.Since(started), "unknown", "creative_result_unconfirmed", reason, "", err)
		_ = g.creativeState().finish(op.Owner, op.ID, "unknown", "creative_result_unconfirmed", ids)
		return
	}
	if mismatch {
		logCreativeFailure(op, recovering, time.Since(started), "failed", "media_type_mismatch", "media_type_mismatch", observedKindCategory(chosen), nil)
		_ = g.creativeState().finish(op.Owner, op.ID, "failed", "media_type_mismatch", ids)
		return
	}
	_ = g.creativeState().finish(op.Owner, op.ID, "completed", "", ids)
}

func (g *gateway) recoverCreative(w http.ResponseWriter, r *http.Request, op *creativeTurn) {
	if op.State == "completed" || op.State == "failed" {
		writeJSON(w, 200, g.creativeTurnObject(op))
		return
	}
	if op.State != "unknown" {
		writeError(w, 409, "creative_operation_pending", "The original operation is still running.")
		return
	}
	if op.MessageID == "" {
		writeError(w, 409, "native_ack_unavailable", "The original ACK is unavailable; no new prompt was sent.")
		return
	}
	if _, ok := g.client.(recoverCreativeClient); !ok {
		writeError(w, 503, "native_recovery_unavailable", "Recovery is unavailable; no prompt was sent.")
		return
	}
	account, err := g.acquireMedia()
	if err != nil {
		mediaError(w, err)
		return
	}
	if g.creativeBindingFor(account) != op.UpstreamBinding {
		g.releaseMedia()
		writeError(w, 409, "upstream_workspace_changed", "Restore the original workspace; no new prompt was sent.")
		return
	}
	if err = g.creativeState().running(op.Owner, op.ID, true); err != nil {
		g.releaseMedia()
		creativeError(w, err)
		return
	}
	go g.runCreative(op, account, mediaInput{N: 1}, nil, true)
	writeJSON(w, 202, g.creativeTurnObject(g.creativeState().turn(op.Owner, op.ID)))
}
