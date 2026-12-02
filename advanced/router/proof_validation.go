package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const maxProofBody = 64 << 10

func readProofBody(body io.Reader) (map[string]any, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxProofBody+1))
	var value map[string]any
	if err != nil || len(data) > maxProofBody || json.Unmarshal(data, &value) != nil || value == nil {
		return nil, errInput
	}
	if uniqueProofJSON(json.NewDecoder(bytes.NewReader(data)), 0) != nil {
		return nil, errInput
	}
	return value, nil
}

func uniqueProofJSON(decoder *json.Decoder, depth int) error {
	if depth > 64 {
		return errInput
	}
	token, err := decoder.Token()
	if err != nil {
		return errInput
	}
	if delim, ok := token.(json.Delim); ok {
		switch delim {
		case '{':
			seen := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				name, ok := key.(string)
				if err != nil || !ok || seen[name] {
					return errInput
				}
				seen[name] = true
				if uniqueProofJSON(decoder, depth+1) != nil {
					return errInput
				}
			}
		case '[':
			for decoder.More() {
				if uniqueProofJSON(decoder, depth+1) != nil {
					return errInput
				}
			}
		default:
			return errInput
		}
		if _, err := decoder.Token(); err != nil {
			return errInput
		}
	}
	return nil
}

// Proof must be checked on the original response, before fixed safe error
// messages replace upstream text. Otherwise sanitization could erase evidence
// of an existing turn and manufacture a stronger refusal than the source.
func validRefusalBody(r *http.Request, h http.Header, headers map[string]string, value map[string]any) bool {
	if !strings.Contains(h.Get("Content-Type"), "json") {
		return false
	}
	if len(h.Values("X-Muse-Turn-Id")) > 0 || len(h.Values("X-Muse-Turn-State")) > 0 {
		return false
	}
	cid := r.Header.Get("X-Muse-Conversation-Id")
	if strings.HasSuffix(r.URL.Path, "/operation") {
		cid = resourceInPath(r.URL.Path)
	}
	if values := h.Values("X-Muse-Conversation-Id"); len(values) > 0 && (len(values) != 1 || cid == "" || values[0] != cid) {
		return false
	}
	for _, key := range []string{"muse", "turn_id", "pending_turn_id", "resource_id", "data", "result", "ack", "acknowledgement"} {
		if _, exists := value[key]; exists {
			return false
		}
	}
	if id, ok := value["id"].(string); ok && (resourcePattern.MatchString(id) || strings.HasPrefix(id, "mtu-") || strings.HasPrefix(id, "video-") || strings.HasPrefix(id, "file-")) {
		return false
	}
	for _, key := range []string{"state", "status"} {
		if state, exists := value[key]; exists && state != "failed" && state != "not_dispatched" {
			return false
		}
	}
	if object, exists := value["object"]; exists && object != "error" && object != "muse.billing_task" && object != "muse.operation" {
		return false
	}
	for key, want := range map[string]string{"dispatch_state": "not_dispatched", "billing_task_id": headers["X-Muse-Billing-Task"], "conversation_id": cid, "request_id": r.Header.Get("Idempotency-Key")} {
		if got, exists := value[key]; exists && got != want {
			return false
		}
	}
	if bound, exists := value["binding"]; exists {
		binding, ok := bound.(map[string]any)
		if !ok || cid == "" || binding["conversation_id"] != cid {
			return false
		}
		revision, err := strconv.ParseInt(r.Header.Get("X-Muse-Expected-Revision"), 10, 64)
		if err != nil || binding["expected_revision"] != float64(revision) {
			return false
		}
	}
	if raw, exists := value["billing"]; exists {
		bill, ok := raw.(map[string]any)
		if !ok || bill["request_id"] != headers["X-Muse-Billing-Task"] || (bill["state"] != "failed" && bill["state"] != "close_pending") {
			return false
		}
	}
	if raw, exists := value["error"]; exists {
		err, ok := raw.(map[string]any)
		if !ok || !validRefusalCodes(err) {
			return false
		}
	}
	return validRefusalCodes(value)
}

// Every supplied code/type is independent evidence. Neither a nested safe
// code nor a safe code beside type may hide a contradictory outer field.
func validRefusalCodes(value map[string]any) bool {
	for _, field := range []string{"code", "type"} {
		raw, exists := value[field]
		if !exists {
			continue
		}
		code, ok := raw.(string)
		if !ok {
			return false
		}
		switch code {
		case "unknown", "pending", "reserved", "running", "in_progress", "queued", "acknowledged", "submission_pending", "creative_operation_reserved", "creative_operation_running", "creative_operation_unknown", "creative_operation_pending", "conversation_operation_pending", "original_image_pending", "operation_in_progress", "operation_dispatch_unknown", "upstream_delivery_unknown", "bound_operation_requires_context", "legacy_operation_conflict", "idempotency_conflict", "billing_task_conflict", "upstream_state_unknown":
			return false
		}
	}
	return true
}
