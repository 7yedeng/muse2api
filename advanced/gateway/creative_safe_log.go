package main

import (
	"encoding/json"
	"io"
	"os"
	"time"
)

// Native turns finish after their admission request has returned. Associate the
// fixed failure metadata with only server-issued public IDs, never the upstream
// session, ACK, owner, prompt, resource location or raw SDK error.
func writeSafeCreativeFailure(w io.Writer, op *creativeTurn, recovering bool, elapsed time.Duration, state, code, reason, observedKind string, err error) {
	phase := "generate"
	if recovering {
		phase = "recover"
	}
	turnID, conversationID, kind := "", "", "unclassified"
	if op != nil {
		if turnPattern.MatchString(op.ID) {
			turnID = op.ID
		}
		if conversationPattern.MatchString(op.Conversation) {
			conversationID = op.Conversation
		}
		if op.Kind == "image" || op.Kind == "video" {
			kind = op.Kind
		}
	}
	if state != "unknown" && state != "failed" {
		state = "unclassified"
	}
	switch code {
	case "upstream_state_unknown", "upstream_workspace_changed", "creative_result_unconfirmed",
		"upstream_auth_required", "upstream_quota_exhausted", "upstream_rate_limited",
		"upstream_invalid_request", "upstream_refusal", "upstream_error", "media_type_mismatch":
	default:
		code = "unclassified"
	}
	switch reason {
	case "sdk_error", "output_registration_failed", "media_output_missing", "matching_media_missing",
		"turn_state_missing", "accepted_message_missing", "media_type_mismatch":
	default:
		reason = "unclassified"
	}
	switch observedKind {
	case "image", "video", "image_and_video":
	default:
		observedKind = ""
	}
	fields := safeErrorFields(safeLogFields{Reason: reason}, err)
	fields.OutcomeUnknown = fields.OutcomeUnknown || state == "unknown"
	causeStatus, causeCode := 0, ""
	if err != nil {
		causeStatus, causeCode, _ = classifyError(err)
	}
	entry := struct {
		TimeUTC        string `json:"time_utc"`
		Event          string `json:"event"`
		Phase          string `json:"phase"`
		TurnID         string `json:"turn_id,omitempty"`
		ConversationID string `json:"conversation_id,omitempty"`
		Kind           string `json:"kind"`
		ElapsedMS      int64  `json:"elapsed_ms"`
		TerminalState  string `json:"terminal_state"`
		TerminalCode   string `json:"terminal_code"`
		CauseStatus    int    `json:"cause_status,omitempty"`
		CauseCode      string `json:"cause_code,omitempty"`
		ObservedKind   string `json:"observed_kind,omitempty"`
		safeLogFields
	}{time.Now().UTC().Format(time.RFC3339Nano), "muse_gateway_creative_failed", phase,
		turnID, conversationID, kind, elapsed.Milliseconds(), state, code, causeStatus, causeCode, observedKind, fields}
	_ = json.NewEncoder(w).Encode(entry)
}

func logCreativeFailure(op *creativeTurn, recovering bool, elapsed time.Duration, state, code, reason, observedKind string, err error) {
	writeSafeCreativeFailure(os.Stderr, op, recovering, elapsed, state, code, reason, observedKind, err)
}
