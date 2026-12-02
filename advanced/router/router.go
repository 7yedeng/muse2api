package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type router struct {
	mu       sync.Mutex
	requests sync.WaitGroup
	closing  bool
	store    *store
	slots    []*slot
	byID     map[string]*slot
	key      string
	legacy   string
	client   *http.Client
	active   map[string]bool
	cursor   int
}

// Local refusal proof exists only for an authenticated fresh billing identity
// before its first creative HTTP attempt. An upstream GET health probe does
// not submit creation. Existing/unknown identities can never acquire proof.
type dispatchProofWriter struct {
	http.ResponseWriter
	task     string
	canProve bool
	router   *router
	owner    string
	status   int
	body     bytes.Buffer
}

func (w *dispatchProofWriter) WriteHeader(status int) {
	if w.canProve && status >= 400 {
		w.status = status
		return
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *dispatchProofWriter) Write(data []byte) (int, error) {
	if w.status != 0 {
		return w.body.Write(data)
	}
	return w.ResponseWriter.Write(data)
}
func (w *dispatchProofWriter) finish() {
	if w.status == 0 {
		return
	}
	rt := w.router
	key := digest(w.owner + "\x00" + w.task)
	rt.mu.Lock()
	if rt.store.failed {
		rt.mu.Unlock()
		safeError(w.ResponseWriter, 503, "router_state_unavailable")
		return
	}
	// Another concurrent request may have reserved this identity after the
	// initial check. A local refusal can never erase that dispatch fence.
	if _, exists := rt.store.data.Intents[key]; exists {
		rt.mu.Unlock()
		w.ResponseWriter.WriteHeader(w.status)
		_, _ = w.ResponseWriter.Write(w.body.Bytes())
		return
	}
	if cached := rt.store.data.Rejections[key]; cached != nil {
		rt.mu.Unlock()
		writeReceipt(w.ResponseWriter, cached)
		return
	}
	headers := map[string]string{"Content-Type": "application/json", "X-Muse-Dispatch-State": "not_dispatched", "X-Muse-Billing-Task": w.task}
	reply := &receipt{Status: w.status, Header: headers, Body: append([]byte(nil), w.body.Bytes()...)}
	rt.store.data.Rejections[key] = reply
	err := rt.store.save()
	rt.mu.Unlock()
	if err != nil {
		safeError(w.ResponseWriter, 503, "router_state_unavailable")
		return
	}
	writeReceipt(w.ResponseWriter, reply)
}
func (w *dispatchProofWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *dispatchProofWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func newRouter(c config) (*router, error) {
	slots, registry, key, err := makeSlots(c)
	if err != nil {
		return nil, err
	}
	s, err := openStore(c.StateFile, registry, c.LegacyDefaultSlot)
	if err != nil {
		return nil, err
	}
	r := &router{store: s, slots: slots, byID: map[string]*slot{}, key: key, legacy: c.LegacyDefaultSlot, client: secureClient(), active: map[string]bool{}}
	for _, sl := range slots {
		r.byID[sl.id] = sl
	}
	return r, nil
}
func (rt *router) close() {
	rt.mu.Lock()
	rt.closing = true
	rt.mu.Unlock()
	rt.client.CloseIdleConnections()
	rt.requests.Wait()
	rt.mu.Lock()
	rt.store.close()
	rt.mu.Unlock()
}
func safeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("X-Should-Retry", "false")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": "Request could not be confirmed. Inspect the original operation; no automatic retry was made."}})
}
func sendJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func single(r *http.Request, name string) bool { return len(r.Header.Values(name)) <= 1 }
func validRID(value string) bool {
	if len(value) < 1 || len(value) > 256 {
		return false
	}
	for _, c := range value {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}
func allowed(r *http.Request) bool {
	p := r.URL.Path
	if r.Method == "GET" {
		if strings.HasPrefix(p, "/v1/muse/billing-tasks/") && ownerPattern.MatchString(strings.TrimPrefix(p, "/v1/muse/billing-tasks/")) {
			return true
		}
		if p == "/v1/models" || p == "/v1/muse/capabilities" || p == "/v1/muse/conversations" {
			return true
		}
		parts := strings.Split(strings.Trim(p, "/"), "/")
		if len(parts) == 3 && parts[0] == "v1" && (parts[1] == "files" || parts[1] == "videos") && resourcePattern.MatchString(parts[2]) {
			return true
		}
		if len(parts) == 4 && parts[0] == "v1" && (parts[1] == "files" || parts[1] == "videos") && resourcePattern.MatchString(parts[2]) && parts[3] == "content" {
			return true
		}
		if len(parts) == 4 && parts[0] == "v1" && parts[1] == "muse" && (parts[2] == "conversations" || parts[2] == "turns") && resourcePattern.MatchString(parts[3]) {
			return true
		}
		if len(parts) == 5 && parts[0] == "v1" && parts[1] == "muse" && parts[2] == "conversations" && resourcePattern.MatchString(parts[3]) && parts[4] == "operation" {
			return true
		}
	}
	if r.Method == "POST" {
		switch p {
		case "/v1/muse/conversations", "/v1/files", "/v1/images/generations", "/v1/images/edits", "/v1/videos", "/v1/chat/completions":
			return true
		}
		parts := strings.Split(strings.Trim(p, "/"), "/")
		return len(parts) == 5 && parts[0] == "v1" && parts[1] == "muse" && parts[2] == "turns" && resourcePattern.MatchString(parts[3]) && parts[4] == "recover"
	}
	return false
}
func resourceInPath(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 3 && (parts[1] == "files" || parts[1] == "videos") {
		return parts[2]
	}
	if len(parts) >= 4 && parts[1] == "muse" && (parts[2] == "conversations" || parts[2] == "turns") {
		return parts[3]
	}
	return ""
}
func (rt *router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rt.mu.Lock()
	if rt.closing {
		rt.mu.Unlock()
		safeError(w, 503, "router_unavailable")
		return
	}
	rt.requests.Add(1)
	rt.mu.Unlock()
	defer rt.requests.Done()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Minute)
	defer cancel()
	r = r.WithContext(ctx)
	w.Header().Set("X-Should-Retry", "false")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !single(r, "Authorization") || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+rt.key)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		safeError(w, 401, "invalid_api_key")
		return
	}
	owner := r.Header.Get("X-Muse-Owner")
	if len(r.Header.Values("X-Muse-Owner")) != 1 || !ownerPattern.MatchString(owner) {
		safeError(w, 403, "trusted_owner_required")
		return
	}
	for _, name := range []string{"Idempotency-Key", "X-Muse-Conversation-Id", "X-Muse-Expected-Revision", "X-Muse-Billing-Task", "Content-Type"} {
		if !single(r, name) {
			safeError(w, 400, "unsupported_request")
			return
		}
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" && !validRID(key) {
		safeError(w, 400, "invalid_idempotency_key")
		return
	}
	if task := r.Header.Get("X-Muse-Billing-Task"); len(r.Header.Values("X-Muse-Billing-Task")) > 0 && (!ownerPattern.MatchString(task) || (r.Method == "POST" && !strings.HasSuffix(r.URL.Path, "/recover") && task != r.Header.Get("Idempotency-Key"))) {
		safeError(w, 400, "invalid_billing_task")
		return
	}
	var proof *dispatchProofWriter
	if r.Method == "POST" && !strings.HasSuffix(r.URL.Path, "/recover") && r.Header.Get("X-Muse-Billing-Task") != "" {
		rt.mu.Lock()
		identity := digest(owner + "\x00" + r.Header.Get("Idempotency-Key"))
		_, exists := rt.store.data.Intents[identity]
		cached := rt.store.data.Rejections[identity]
		failed := rt.store.failed
		rt.mu.Unlock()
		if failed {
			safeError(w, 503, "router_state_unavailable")
			return
		}
		if cached != nil {
			writeReceipt(w, cached)
			return
		}
		proof = &dispatchProofWriter{ResponseWriter: w, task: r.Header.Get("X-Muse-Billing-Task"), canProve: !exists, router: rt, owner: owner}
		w = proof
		defer proof.finish()
	}
	if r.URL.RawQuery != "" || r.URL.RawPath != "" || strings.Contains(r.URL.Path, "//") || !allowed(r) {
		safeError(w, 404, "not_found")
		return
	}
	if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/muse/billing-tasks/") {
		task := strings.TrimPrefix(r.URL.Path, "/v1/muse/billing-tasks/")
		if header := r.Header.Get("X-Muse-Billing-Task"); header != "" && header != task {
			safeError(w, 400, "invalid_billing_task")
			return
		}
		rt.mu.Lock()
		rejected := rt.store.data.Rejections[digest(owner+"\x00"+task)]
		failed := rt.store.failed
		rt.mu.Unlock()
		if failed {
			safeError(w, 503, "router_state_unavailable")
			return
		}
		if rejected != nil {
			w.Header().Set("X-Muse-Billing-Task", task)
			w.Header().Set("X-Muse-Dispatch-State", "not_dispatched")
			sendJSON(w, 200, map[string]any{"object": "muse.billing_task", "state": "failed", "billing_task_id": task, "dispatch_state": "not_dispatched"})
			return
		}
	}
	if r.Method == "GET" && r.Header.Get("X-Muse-Conversation-Id") == "" && (r.URL.Path == "/v1/muse/capabilities" || r.URL.Path == "/v1/models" || r.URL.Path == "/v1/muse/conversations") {
		rt.aggregate(w, r, owner)
		return
	}
	in, err := parseInput(r)
	if err != nil {
		safeError(w, 400, "unsupported_request")
		return
	}
	create := r.Method == "POST" && !strings.HasSuffix(r.URL.Path, "/recover")
	if create && (r.URL.Path == "/v1/muse/conversations" || r.Header.Get("X-Muse-Conversation-Id") != "") && r.Header.Get("Idempotency-Key") == "" {
		safeError(w, 400, "turn_identity_required")
		return
	}
	if create {
		rt.refreshNewAvailability(r, owner, in)
	}
	sl, intentKey, old, status, code := rt.prepare(r, owner, in, create)
	if status != 0 {
		safeError(w, status, code)
		return
	}
	if old != nil {
		if old.Reply != nil {
			writeReceipt(w, old.Reply)
			return
		}
		if old.ProjectIdentity != nil && rt.recoverProject(w, r, owner, intentKey, *old) {
			return
		}
		safeError(w, 409, "operation_dispatch_unknown")
		return
	}
	if intentKey != "" {
		defer func() { rt.mu.Lock(); delete(rt.active, intentKey); rt.mu.Unlock() }()
	}
	if proof != nil {
		proof.canProve = false
	}
	response, err := rt.dispatch(r.Context(), r, sl, in.body)
	if err != nil {
		rt.block(sl)
		safeError(w, 502, "upstream_delivery_unknown")
		return
	}
	defer response.Body.Close()
	rt.respond(w, r, response, owner, sl, intentKey)
}

// Probe only before an unbound allocation. These are read-only health calls;
// an existing project, upload default, intent or reference never changes slot.
func (rt *router) refreshNewAvailability(r *http.Request, owner string, in requestInput) {
	if r.Header.Get("X-Muse-Conversation-Id") != "" || len(in.refs) > 0 {
		return
	}
	rt.mu.Lock()
	_, known := rt.store.data.Intents[digest(owner+"\x00"+r.Header.Get("Idempotency-Key"))]
	materialDefault := r.URL.Path == "/v1/files" && rt.store.data.Defaults[owner] != ""
	failed := rt.store.failed
	rt.mu.Unlock()
	if known || materialDefault || failed {
		return
	}
	var wg sync.WaitGroup
	for _, sl := range rt.slots {
		if sl.disabled {
			continue
		}
		wg.Add(1)
		go func(sl *slot) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			probe := r.Clone(ctx)
			probe.Method = "GET"
			probe.URL.Path = "/health"
			response, err := rt.dispatch(ctx, probe, sl, nil)
			if err != nil {
				rt.block(sl)
				return
			}
			defer response.Body.Close()
			body, err := io.ReadAll(io.LimitReader(response.Body, 4097))
			var health struct {
				Status   string `json:"status"`
				Upstream string `json:"upstream"`
			}
			if err != nil || len(body) > 4096 || response.StatusCode != 200 || json.Unmarshal(body, &health) != nil || health.Status != "ok" || health.Upstream != "ready" {
				rt.block(sl)
			}
		}(sl)
	}
	wg.Wait()
}
func writeReceipt(w http.ResponseWriter, reply *receipt) {
	for key, value := range reply.Header {
		w.Header().Set(key, value)
	}
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(reply.Status)
	_, _ = w.Write(reply.Body)
}
func randomToken() string {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("secure random unavailable")
	}
	return hex.EncodeToString(raw[:])
}

// prepare executes under a single state lock. Nothing reaches a Gateway before
// its route intention has reached stable storage. The lock is released for I/O.
func (rt *router) prepare(r *http.Request, owner string, in requestInput, create bool) (*slot, string, *intent, int, string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.store.failed {
		return nil, "", nil, 503, "router_state_unavailable"
	}
	key := r.Header.Get("Idempotency-Key")
	ik := ""
	if create && key != "" {
		ik = digest(owner + "\x00" + key)
		if rejected := rt.store.data.Rejections[ik]; rejected != nil {
			return nil, ik, &intent{Reply: rejected}, 0, ""
		}
		if old, ok := rt.store.data.Intents[ik]; ok {
			if old.Fingerprint != in.fingerprint {
				return nil, "", nil, 409, "idempotency_conflict"
			}
			if rt.active[ik] {
				return nil, "", nil, 409, "operation_in_progress"
			}
			return rt.byID[old.Slot], ik, &old, 0, ""
		}
	}
	chosen := ""
	if strings.HasPrefix(r.URL.Path, "/v1/muse/billing-tasks/") {
		task := strings.TrimPrefix(r.URL.Path, "/v1/muse/billing-tasks/")
		if header := r.Header.Get("X-Muse-Billing-Task"); header != "" && header != task {
			return nil, "", nil, 400, "invalid_billing_task"
		}
		in, ok := rt.store.data.Intents[digest(owner+"\x00"+task)]
		if !ok {
			return nil, "", nil, 404, "route_not_found"
		}
		chosen = in.Slot
	}
	ids := append([]string{}, in.refs...)
	if id := resourceInPath(r.URL.Path); id != "" {
		ids = append(ids, id)
	}
	if id := r.Header.Get("X-Muse-Conversation-Id"); id != "" {
		if !strings.HasPrefix(id, "mcv-") || !resourcePattern.MatchString(id) {
			return nil, "", nil, 400, "invalid_conversation_id"
		}
		ids = append(ids, id)
	}
	for _, id := range ids {
		b, ok := rt.store.data.Resources[id]
		if ok && b.Owner != owner {
			return nil, "", nil, 404, "not_found"
		}
		bound := b.Slot
		if !ok {
			if rt.legacy == "" {
				return nil, "", nil, 404, "route_not_found"
			}
			bound = rt.legacy // Explicit operator migration fallback only; Gateway checks owner.
		}
		if chosen != "" && chosen != bound {
			return nil, "", nil, 409, "cross_slot_reference"
		}
		chosen = bound
	}
	if strings.HasSuffix(r.URL.Path, "/operation") && key != "" {
		if old, ok := rt.store.data.Intents[digest(owner+"\x00"+key)]; ok && chosen != old.Slot {
			return nil, "", nil, 409, "operation_route_conflict"
		}
	}
	if chosen == "" && !create {
		return nil, "", nil, 404, "route_not_found"
	}
	if chosen == "" && r.URL.Path == "/v1/files" {
		chosen = rt.store.data.Defaults[owner]
	}
	if chosen == "" {
		counts := map[string]int{}
		for id, b := range rt.store.data.Resources {
			if strings.HasPrefix(id, "mcv-") {
				counts[b.Slot]++
			}
		}
		best := int(^uint(0) >> 1)
		for offset := 0; offset < len(rt.slots); offset++ {
			sl := rt.slots[(rt.cursor+offset)%len(rt.slots)]
			if !sl.disabled && !time.Now().Before(sl.blockedUntil) && counts[sl.id] < best {
				chosen = sl.id
				best = counts[sl.id]
			}
		}
		if chosen == "" {
			return nil, "", nil, 503, "no_available_slot"
		}
		rt.cursor = (rt.cursor + 1) % len(rt.slots)
	}
	if create {
		if ik == "" {
			ik = digest(owner + "\x00anonymous\x00" + randomToken())
		}
		if in.projectIdentity != nil {
			identity := digest(owner + "\x00" + in.projectIdentity["client_id"] + "\x00" + in.projectIdentity["client_chat_id"])
			if previous, ok := rt.store.data.Projects[identity]; ok && previous != ik {
				return nil, "", nil, 409, "project_identity_exists"
			}
			rt.store.data.Projects[identity] = ik
		}
		rt.store.data.Intents[ik] = intent{Slot: chosen, Fingerprint: in.fingerprint, ProjectIdentity: in.projectIdentity}
		if r.URL.Path == "/v1/files" && r.Header.Get("X-Muse-Conversation-Id") == "" && rt.store.data.Defaults[owner] == "" {
			rt.store.data.Defaults[owner] = chosen
		}
		if rt.store.save() != nil {
			return nil, "", nil, 503, "router_state_unavailable"
		}
		rt.active[ik] = true
	}
	return rt.byID[chosen], ik, nil, 0, ""
}
func (rt *router) block(sl *slot) {
	rt.mu.Lock()
	sl.blockedUntil = time.Now().Add(30 * time.Second)
	rt.mu.Unlock()
}
func (rt *router) dispatch(ctx context.Context, original *http.Request, sl *slot, body []byte) (*http.Response, error) {
	u := *sl.base
	u.Path = original.URL.Path
	req, err := http.NewRequestWithContext(ctx, original.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("upstream unavailable")
	}
	// Strict allowlist: never forward client Host, cookies, forwarding headers,
	// proxy credentials, arbitrary routing headers, or hop-by-hop headers.
	for _, name := range []string{"Content-Type", "Accept", "Idempotency-Key", "X-Muse-Owner", "X-Muse-Conversation-Id", "X-Muse-Expected-Revision", "X-Muse-Billing-Task", "X-Muse-Task", "Range", "If-Range"} {
		if v := original.Header.Get(name); v != "" {
			req.Header.Set(name, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+sl.key)
	// GetBody=nil disables Transport's automatic retry on a reused connection.
	req.GetBody = nil
	return rt.client.Do(req)
}
func contextHeaders(h http.Header) (map[string]string, error) {
	out := map[string]string{}
	if values := h.Values("X-Muse-Billing-Task"); len(values) > 0 {
		if len(values) != 1 || !ownerPattern.MatchString(values[0]) {
			return nil, errInput
		}
		out["X-Muse-Billing-Task"] = values[0]
	}
	if values := h.Values("X-Muse-Dispatch-State"); len(values) > 0 {
		if len(values) != 1 || values[0] != "not_dispatched" || out["X-Muse-Billing-Task"] == "" {
			return nil, errInput
		}
		out["X-Muse-Dispatch-State"] = values[0]
	}
	for _, key := range []string{"X-Muse-Conversation-Id", "X-Muse-Turn-Id", "X-Muse-Revision", "X-Muse-Confirmed-Revision", "X-Muse-Turn-State"} {
		value := h.Get(key)
		if len(value) <= 256 && !strings.ContainsAny(value, "\r\n") && value != "" {
			out[key] = value
		}
	}
	return out, nil
}
func collectOutputIDs(raw any, key string, ids map[string]bool) {
	switch v := raw.(type) {
	case map[string]any:
		for k, child := range v {
			collectOutputIDs(child, k, ids)
		}
	case []any:
		for _, child := range v {
			collectOutputIDs(child, key, ids)
		}
	case string:
		switch key {
		case "id", "file_id", "resource_id", "conversation_id", "turn_id", "pending_turn_id":
			if resourcePattern.MatchString(v) {
				ids[v] = true
			}
		}
	}
}

func sanitizeErrors(raw any) bool {
	changed := false
	switch obj := raw.(type) {
	case map[string]any:
		for key, value := range obj {
			if key == "error" && value != nil {
				obj[key] = map[string]string{"code": "upstream_operation_failed", "message": "Inspect the original operation. No automatic retry was made."}
				changed = true
				continue
			}
			if key == "error_code" && value != nil && value != "" {
				obj[key] = "upstream_operation_failed"
				changed = true
				continue
			}
			if sanitizeErrors(value) {
				changed = true
			}
		}
	case []any:
		for _, value := range obj {
			if sanitizeErrors(value) {
				changed = true
			}
		}
	}
	return changed
}

func responseContext(raw any, headers map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range headers {
		if strings.HasPrefix(key, "X-Muse-") && key != "X-Muse-Dispatch-State" {
			out[key] = value
		}
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	if meta, ok := obj["muse"].(map[string]any); ok {
		for key, header := range map[string]string{"conversation_id": "X-Muse-Conversation-Id", "turn_id": "X-Muse-Turn-Id", "revision": "X-Muse-Revision", "confirmed_revision": "X-Muse-Confirmed-Revision", "state": "X-Muse-Turn-State"} {
			if value, exists := meta[key]; exists && value != "" {
				out[header] = fmt.Sprint(value)
			}
		}
	}
	if id, ok := obj["id"].(string); ok && strings.HasPrefix(id, "mcv-") {
		out["X-Muse-Conversation-Id"] = id
		if revision, ok := obj["revision"]; ok {
			out["X-Muse-Revision"] = fmt.Sprint(revision)
		}
		if revision, ok := obj["confirmed_revision"]; ok {
			out["X-Muse-Confirmed-Revision"] = fmt.Sprint(revision)
		}
	}
	return out
}

func (rt *router) commit(owner string, sl *slot, raw any, headers map[string]string, intentKey string, reply *receipt) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.store.failed {
		return errState
	}
	ids := map[string]bool{}
	collectOutputIDs(raw, "", ids)
	for _, key := range []string{"X-Muse-Conversation-Id", "X-Muse-Turn-Id"} {
		if value := headers[key]; resourcePattern.MatchString(value) {
			ids[value] = true
		}
	}
	for id := range ids {
		if old, ok := rt.store.data.Resources[id]; ok && (old.Owner != owner || old.Slot != sl.id) {
			rt.store.failed = true
			return errState
		}
	}
	for id := range ids {
		saved := map[string]string{"resource_id": id}
		if old, ok := rt.store.data.Resources[id]; ok {
			for key, value := range old.Context {
				saved[key] = value
			}
		}
		for key, value := range responseContext(raw, headers) {
			saved[key] = value
		}
		rt.store.data.Resources[id] = binding{Owner: owner, Slot: sl.id, Context: saved}
	}
	if intentKey != "" && reply != nil {
		in, ok := rt.store.data.Intents[intentKey]
		if !ok || in.Slot != sl.id {
			rt.store.failed = true
			return errState
		}
		in.Reply = reply
		rt.store.data.Intents[intentKey] = in
	}
	return rt.store.save()
}
func (rt *router) respond(w http.ResponseWriter, r *http.Request, response *http.Response, owner string, sl *slot, ik string) {
	headers, headerErr := contextHeaders(response.Header)
	if headerErr != nil {
		safeError(w, 502, "upstream_response_unknown")
		return
	}
	if task := r.Header.Get("X-Muse-Billing-Task"); task != "" && headers["X-Muse-Billing-Task"] != "" && task != headers["X-Muse-Billing-Task"] {
		safeError(w, 502, "upstream_response_unknown")
		return
	}
	proofLookup := r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/muse/billing-tasks/") && response.StatusCode == 200 && headers["X-Muse-Billing-Task"] == strings.TrimPrefix(r.URL.Path, "/v1/muse/billing-tasks/")
	if headers["X-Muse-Dispatch-State"] != "" {
		proofCreate := r.Method == "POST" && !strings.HasSuffix(r.URL.Path, "/recover") && response.StatusCode >= 400 && response.StatusCode < 500 && headers["X-Muse-Billing-Task"] == r.Header.Get("X-Muse-Billing-Task")
		if !proofLookup && !proofCreate {
			safeError(w, 502, "upstream_response_unknown")
			return
		}
	}
	if response.StatusCode >= 300 {
		if headers["X-Muse-Dispatch-State"] != "" {
			source, err := readProofBody(response.Body)
			if err != nil || !validRefusalBody(r, response.Header, headers, source) {
				safeError(w, 502, "upstream_response_unknown")
				return
			}
		}
		if response.StatusCode == 401 || response.StatusCode == 403 || response.StatusCode == 429 || response.StatusCode >= 500 {
			rt.block(sl)
		}
		status := response.StatusCode
		if status >= 300 && status < 400 {
			status = 502
		}
		body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": "upstream_request_failed", "message": "The original request failed. No automatic retry was made."}})
		headers["Content-Type"] = "application/json"
		reply := &receipt{Status: status, Header: headers, Body: body}
		if rt.commit(owner, sl, nil, headers, ik, reply) != nil {
			safeError(w, 503, "router_state_unavailable")
			return
		}
		writeReceipt(w, reply)
		return
	}
	ct := response.Header.Get("Content-Type")
	if proofLookup && headers["X-Muse-Dispatch-State"] != "" && !strings.Contains(ct, "json") {
		safeError(w, 502, "upstream_response_unknown")
		return
	}
	if strings.HasPrefix(ct, "text/event-stream") {
		rt.streamSSE(w, response, owner, sl, headers, ik)
		return
	}
	if strings.Contains(ct, "json") {
		limit := maxJSON
		if headers["X-Muse-Dispatch-State"] != "" {
			limit = maxProofBody
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit+1)))
		var raw any
		if err != nil || len(body) > limit || json.Unmarshal(body, &raw) != nil {
			safeError(w, 502, "upstream_response_unknown")
			return
		}
		if headers["X-Muse-Dispatch-State"] != "" && proofLookup {
			obj, decodeErr := readProofBody(bytes.NewReader(body))
			if decodeErr != nil || !validRefusalBody(r, response.Header, headers, obj) || obj["state"] != "failed" || obj["dispatch_state"] != "not_dispatched" || obj["billing_task_id"] != headers["X-Muse-Billing-Task"] {
				safeError(w, 502, "upstream_response_unknown")
				return
			}
		}
		if sanitizeErrors(raw) {
			body, _ = json.Marshal(raw)
		}
		headers["Content-Type"] = "application/json"
		reply := &receipt{Status: response.StatusCode, Header: headers, Body: body}
		if rt.commit(owner, sl, raw, headers, ik, reply) != nil {
			safeError(w, 503, "router_state_unavailable")
			return
		}
		writeReceipt(w, reply)
		return
	}
	if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/content") {
		safeError(w, 502, "upstream_response_unknown")
		return
	}
	if response.ContentLength > maxBinary {
		safeError(w, 502, "upstream_response_too_large")
		return
	}
	if rt.commit(owner, sl, map[string]any{"id": resourceInPath(r.URL.Path)}, headers, "", nil) != nil {
		safeError(w, 503, "router_state_unavailable")
		return
	}
	for key, value := range headers {
		w.Header().Set(key, value)
	}
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Disposition", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := response.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, copyErr := io.Copy(w, io.LimitReader(response.Body, maxBinary))
	var extra [1]byte
	n, readErr := response.Body.Read(extra[:])
	if copyErr != nil || n != 0 || (readErr != nil && readErr != io.EOF) {
		panic(http.ErrAbortHandler)
	}
}
func (rt *router) streamSSE(w http.ResponseWriter, response *http.Response, owner string, sl *slot, headers map[string]string, ik string) {
	if rt.commit(owner, sl, nil, headers, "", nil) != nil {
		safeError(w, 503, "router_state_unavailable")
		return
	}
	for key, value := range headers {
		w.Header().Set(key, value)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(response.StatusCode)
	reader := bufio.NewScanner(response.Body)
	reader.Buffer(make([]byte, 4096), 2<<20)
	var event bytes.Buffer
	total := 0
	for reader.Scan() {
		line := reader.Text()
		total += len(line) + 1
		if total > maxJSON {
			return
		}
		event.WriteString(line)
		event.WriteByte('\n')
		if line != "" {
			continue
		}
		lines := strings.Split(event.String(), "\n")
		dataLines := []string{}
		for _, part := range lines {
			if strings.HasPrefix(part, "data:") {
				dataLines = append(dataLines, strings.TrimPrefix(strings.TrimPrefix(part, "data:"), " "))
			}
		}
		data := strings.Join(dataLines, "\n")
		output := event.Bytes()
		if len(dataLines) > 0 && strings.TrimSpace(data) != "[DONE]" {
			var raw any
			if json.Unmarshal([]byte(data), &raw) != nil {
				return
			}
			if sanitizeErrors(raw) {
				encoded, _ := json.Marshal(raw)
				var rebuilt bytes.Buffer
				for _, part := range lines {
					if part != "" && !strings.HasPrefix(part, "data:") {
						rebuilt.WriteString(part)
						rebuilt.WriteByte('\n')
					}
				}
				rebuilt.WriteString("data: ")
				rebuilt.Write(encoded)
				rebuilt.WriteString("\n\n")
				output = rebuilt.Bytes()
			}
			if rt.commit(owner, sl, raw, headers, "", nil) != nil {
				return
			}
		}
		if _, err := w.Write(output); err != nil {
			return
		}
		event.Reset()
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	// Streaming creations intentionally retain their dispatch fence. Repeating
	// the POST cannot regenerate; the client must query its original operation.
}

func (rt *router) recoverProject(w http.ResponseWriter, r *http.Request, owner, ik string, in intent) bool {
	// A response lost after create is recovered with a read-only list on the
	// original slot, never another create. Exact identity is unique per owner
	// in Gateway. Also verify every public creation field to avoid ambiguity.
	original := r.Clone(r.Context())
	original.Method = "GET"
	original.URL.Path = "/v1/muse/conversations"
	response, err := rt.dispatch(r.Context(), original, rt.byID[in.Slot], nil)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxJSON+1))
	if err != nil || len(body) > maxJSON {
		return false
	}
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if json.Unmarshal(body, &list) != nil {
		return false
	}
	var match map[string]any
	for _, item := range list.Data {
		matched := true
		for key, value := range in.ProjectIdentity {
			if item[key] != value {
				matched = false
			}
		}
		if !matched {
			continue
		}
		if match != nil {
			return false
		}
		match = item
	}
	if match == nil {
		return false
	}
	sanitizeErrors(match)
	id, _ := match["id"].(string)
	if !strings.HasPrefix(id, "mcv-") || !resourcePattern.MatchString(id) {
		return false
	}
	raw, _ := json.Marshal(match)
	reply := &receipt{Status: 200, Header: map[string]string{"Content-Type": "application/json"}, Body: raw}
	if rt.commit(owner, rt.byID[in.Slot], match, reply.Header, ik, reply) != nil {
		safeError(w, 503, "router_state_unavailable")
		return true
	}
	writeReceipt(w, reply)
	return true
}

func (rt *router) aggregate(w http.ResponseWriter, r *http.Request, owner string) {
	rt.mu.Lock()
	failed := rt.store.failed
	rt.mu.Unlock()
	if failed {
		safeError(w, 503, "router_state_unavailable")
		return
	}
	var all []map[string]any
	for _, sl := range rt.slots {
		if sl.disabled {
			continue
		}
		response, err := rt.dispatch(r.Context(), r, sl, nil)
		if err != nil {
			rt.block(sl)
			safeError(w, 503, "pool_view_incomplete")
			return
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxJSON+1))
		response.Body.Close()
		var raw map[string]any
		if readErr != nil || response.StatusCode != 200 || len(body) > maxJSON || json.Unmarshal(body, &raw) != nil {
			rt.block(sl)
			safeError(w, 503, "pool_view_incomplete")
			return
		}
		sanitizeErrors(raw)
		if r.URL.Path == "/v1/muse/conversations" {
			rows, ok := raw["data"].([]any)
			if !ok {
				safeError(w, 502, "invalid_pool_view")
				return
			}
			for _, row := range rows {
				item, ok := row.(map[string]any)
				if !ok {
					safeError(w, 502, "invalid_pool_view")
					return
				}
				id, _ := item["id"].(string)
				rt.mu.Lock()
				binding, known := rt.store.data.Resources[id]
				rt.mu.Unlock()
				// Only expose router-known owner resources. Explicit legacy slot
				// may supply historical resources after its second owner check.
				if (!known && rt.legacy != sl.id) || (known && (binding.Owner != owner || binding.Slot != sl.id)) {
					continue
				}
				if !strings.HasPrefix(id, "mcv-") || !resourcePattern.MatchString(id) {
					safeError(w, 502, "invalid_pool_view")
					return
				}
				if rt.commit(owner, sl, item, nil, "", nil) != nil {
					safeError(w, 503, "router_state_unavailable")
					return
				}
				all = append(all, item)
			}
		} else {
			all = append(all, raw)
		}
	}
	if r.URL.Path == "/v1/muse/conversations" {
		sort.Slice(all, func(i, j int) bool { return fmt.Sprint(all[i]["id"]) < fmt.Sprint(all[j]["id"]) })
		sendJSON(w, 200, map[string]any{"object": "list", "data": all, "has_more": false, "router_pagination": "unpaginated_complete_active_slots"})
		return
	}
	if len(all) == 0 {
		safeError(w, 503, "no_available_slot")
		return
	}
	if r.URL.Path == "/v1/models" {
		common := map[string]map[string]any{}
		for i, raw := range all {
			rows, ok := raw["data"].([]any)
			if !ok {
				safeError(w, 502, "invalid_pool_view")
				return
			}
			seen := map[string]bool{}
			for _, row := range rows {
				if item, ok := row.(map[string]any); ok {
					if id, ok := item["id"].(string); ok {
						seen[id] = true
						if i == 0 {
							common[id] = item
						}
					}
				}
			}
			for id := range common {
				if !seen[id] {
					delete(common, id)
				}
			}
		}
		rows := []any{}
		keys := []string{}
		for key := range common {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			rows = append(rows, common[key])
		}
		sendJSON(w, 200, map[string]any{"object": "list", "data": rows})
		return
	}
	common := all[0]
	for _, raw := range all[1:] {
		for key, value := range common {
			a, _ := json.Marshal(value)
			b, _ := json.Marshal(raw[key])
			if !bytes.Equal(a, b) {
				if _, ok := value.(bool); ok {
					common[key] = false
				} else {
					delete(common, key)
				}
			}
		}
	}
	common["router"] = map[string]any{"active_slots": len(all), "partial": false, "allocation": "new_projects_only"}
	sendJSON(w, 200, common)
}
