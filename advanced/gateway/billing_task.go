package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

const billingTaskHeader = "X-Muse-Billing-Task"
const dispatchStateHeader = "X-Muse-Dispatch-State"

func billingCreationRequest(r *http.Request) bool {
	return r.Header.Get(billingTaskHeader) != "" && r.Method == http.MethodPost &&
		(r.URL.Path == "/v1/videos" || r.URL.Path == "/v1/images/generations" || r.URL.Path == "/v1/images/edits")
}

// Concurrent deliveries of one relay intent cannot independently declare that
// intent unsubmitted while the other request is reserving it.
func (g *gateway) beginBillingCreation(w http.ResponseWriter, r *http.Request) (func(), bool) {
	key := imageBillingKey(ownerHash(r), r.Header.Get(billingTaskHeader))
	g.billingCreationMu.Lock()
	defer g.billingCreationMu.Unlock()
	if g.billingCreations == nil {
		g.billingCreations = map[string]bool{}
	}
	if g.billingCreations[key] {
		writeError(w, 409, "billing_task_in_progress", "Query the original billing task; no creation was replayed.")
		return nil, false
	}
	if g.media != nil && g.media.billingRejection(ownerHash(r), r.Header.Get(billingTaskHeader)) != nil {
		if !g.billingIntentAbsent(ownerHash(r), r.Header.Get(billingTaskHeader)) {
			writeError(w, 503, "billing_receipt_conflict", "Original billing state requires inspection; no creation was submitted.")
			return nil, false
		}
		w.Header().Set(billingTaskHeader, r.Header.Get(billingTaskHeader))
		w.Header().Set(dispatchStateHeader, "not_dispatched")
		writeJSON(w, 409, billingRejectionObject(g.media.billingRejection(ownerHash(r), r.Header.Get(billingTaskHeader))))
		return nil, false
	}
	g.billingCreations[key] = true
	return func() {
		g.billingCreationMu.Lock()
		delete(g.billingCreations, key)
		g.billingCreationMu.Unlock()
	}, true
}

type billingAdmissionWriter struct {
	http.ResponseWriter
	gateway *gateway
	request *http.Request
	wrote   bool
}

func (w *billingAdmissionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *billingAdmissionWriter) Write(body []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *billingAdmissionWriter) WriteHeader(status int) {
	if w.wrote {
		return
	}
	w.wrote = true
	if status >= 400 && status < 500 && w.gateway.billingIntentAbsent(ownerHash(w.request), w.request.Header.Get(billingTaskHeader)) &&
		w.gateway.media.saveBillingRejection(ownerHash(w.request), w.request.Header.Get(billingTaskHeader)) == nil {
		// Only a trusted creation rejection before ANY durable original intent
		// may release the relay's hold. Unknown outcomes and 5xx never do so.
		w.Header().Set(billingTaskHeader, w.request.Header.Get(billingTaskHeader))
		w.Header().Set(dispatchStateHeader, "not_dispatched")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (g *gateway) billingIntentAbsent(owner, task string) bool {
	if g.media == nil || g.initCreative() != nil {
		return false
	}
	store := g.creativeState()
	store.mu.Lock()
	uncertain := store.closed || store.poisoned
	for _, op := range store.state.Turns {
		if op.Owner == owner && op.BillingTaskID == task {
			uncertain = true
			break
		}
	}
	store.mu.Unlock()
	if uncertain {
		return false
	}
	g.media.mu.Lock()
	defer g.media.mu.Unlock()
	for _, job := range g.media.jobs {
		if job.Owner == owner && job.BillingTaskID == task {
			return false
		}
	}
	return g.media.imageJobs[imageBillingKey(owner, task)] == nil
}

func validBillingTask(id string) bool { return id == "" || creativeOwnerPattern.MatchString(id) }

func billingFingerprint(original, id string) string {
	if id == "" {
		return original // Preserve every pre-billing operation fingerprint.
	}
	digest := sha256.Sum256([]byte("muse-billing-task-v1\x00" + original + "\x00" + id))
	return hex.EncodeToString(digest[:])
}

func addBillingTask(value map[string]any, id string) {
	if id != "" {
		value["billing_task_id"] = id
	}
}

// This is an internal association, not caller-provided billing authority. The
// authenticated relay must strip customer values and set its own opaque ID.
func (g *gateway) validateBillingTaskHeader(w http.ResponseWriter, r *http.Request) bool {
	values := r.Header.Values(billingTaskHeader)
	if len(values) == 0 {
		return true
	}
	if !g.authorized(r) {
		writeError(w, 401, "invalid_api_key", "A valid instance key is required.")
		return false
	}
	if !g.trustedRelayOwner || g.standaloneOwnerID != "" {
		writeError(w, 400, "billing_task_header_not_allowed", "Billing task associations require trusted relay-owner mode.")
		return false
	}
	if len(values) != 1 || !creativeOwnerPattern.MatchString(values[0]) || len(r.Header.Values("X-Muse-Owner")) != 1 || !creativeOwnerPattern.MatchString(r.Header.Get("X-Muse-Owner")) {
		writeError(w, 400, "invalid_billing_task", "Use a single opaque billing task and relay owner.")
		return false
	}
	return true
}

func billingTaskMatches(w http.ResponseWriter, r *http.Request, saved string) bool {
	if supplied := r.Header.Get(billingTaskHeader); supplied != "" && supplied != saved {
		writeError(w, 409, "billing_task_conflict", "The original resource has a different billing association.")
		return false
	}
	return true
}

func (g *gateway) billingTaskRoute(w http.ResponseWriter, r *http.Request) bool {
	const prefix = "/v1/muse/billing-tasks/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return false
	}
	if !g.trustedRelayOwner || g.standaloneOwnerID != "" || !g.authorized(r) || len(r.Header.Values("X-Muse-Owner")) != 1 || !creativeOwnerPattern.MatchString(r.Header.Get("X-Muse-Owner")) {
		writeError(w, 404, "not_found", "Billing task not found.")
		return true
	}
	if !method(w, r, http.MethodGet) {
		return true
	}
	id := strings.TrimPrefix(r.URL.Path, prefix)
	if !creativeOwnerPattern.MatchString(id) || r.URL.RawQuery != "" {
		writeError(w, 404, "not_found", "Billing task not found.")
		return true
	}
	if !billingTaskMatches(w, r, id) {
		return true
	}
	owner := ownerHash(r)
	if err := g.initCreative(); err == nil {
		store := g.creativeState()
		store.mu.Lock()
		var found *creativeTurn
		for _, op := range store.state.Turns {
			if op.Owner == owner && op.BillingTaskID == id {
				copy := *op
				found = &copy
				break
			}
		}
		store.mu.Unlock()
		if found != nil {
			g.creativeHeaders(w, found)
			writeJSON(w, 200, g.creativeTurnObject(found))
			return true
		}
	}
	if g.media != nil {
		g.media.mu.Lock()
		var video *videoJob
		for _, job := range g.media.jobs {
			if job.Owner == owner && job.BillingTaskID == id {
				copy := *job
				video = &copy
				break
			}
		}
		image := g.media.imageJobs[imageBillingKey(owner, id)]
		if image != nil {
			copy := *image
			image = &copy
		}
		g.media.mu.Unlock()
		if video != nil {
			writeJSON(w, 200, videoObject(*video))
			return true
		}
		if image != nil {
			writeJSON(w, 200, g.media.imageJobObject(image))
			return true
		}
		if rejection := g.media.billingRejection(owner, id); rejection != nil {
			w.Header().Set(billingTaskHeader, id)
			w.Header().Set(dispatchStateHeader, "not_dispatched")
			writeJSON(w, 200, billingRejectionObject(rejection))
			return true
		}
	}
	writeError(w, 404, "not_found", "Billing task not found.")
	return true
}
