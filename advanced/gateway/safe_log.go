package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

// The SDK may attach credential-bearing errors. This handler constructs a new
// record from fixed categories; it never forwards a record or raw attribute.
type safeSDKHandler struct {
	sink *safeLogSink
	base safeLogFields
}

type safeLogSink struct {
	mu sync.Mutex
	w  io.Writer
}

type safeLogFields struct {
	Stage               string   `json:"stage,omitempty"`
	Reason              string   `json:"reason,omitempty"`
	HTTPStatus          int      `json:"http_status,omitempty"`
	Attempt             int      `json:"attempt,omitempty"`
	ErrorKind           string   `json:"error_kind,omitempty"`
	HandshakeHTTPStatus int      `json:"handshake_http_status,omitempty"`
	ErrorMarkers        []string `json:"error_markers,omitempty"`
	OutcomeUnknown      bool     `json:"outcome_unknown,omitempty"`
}

func newSafeSDKHandler(w io.Writer) slog.Handler {
	return &safeSDKHandler{sink: &safeLogSink{w: w}}
}

func (*safeSDKHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *safeSDKHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.base = h.base
	clone.base.apply(attrs)
	return &clone
}

func (h *safeSDKHandler) WithGroup(string) slog.Handler { return h }

func (h *safeSDKHandler) Handle(_ context.Context, record slog.Record) error {
	event := ""
	switch record.Message {
	case "连接 hatch 网关失败":
		event = "muse_hatch_connect_failed"
	case "节点注册失败（可忽略）":
		event = "muse_node_registration_failed"
	case "muse_unknown_vm_recovery":
		event = "muse_unknown_vm_recovery"
	default:
		return nil
	}
	fields := h.base
	record.Attrs(func(attr slog.Attr) bool { fields.apply([]slog.Attr{attr}); return true })
	entry := struct {
		TimeUTC string `json:"time_utc"`
		Event   string `json:"event"`
		safeLogFields
	}{time.Now().UTC().Format(time.RFC3339Nano), event, fields}
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	return json.NewEncoder(h.sink.w).Encode(entry)
}

func (f *safeLogFields) apply(attrs []slog.Attr) {
	for _, attr := range attrs {
		value := attr.Value.Resolve()
		switch attr.Key {
		case "stage":
			if value.Kind() == slog.KindString {
				switch value.String() {
				case "session_check", "selection_changed", "wake_request", "wake_response", "retry_connect", "stopped":
					f.Stage = value.String()
				}
			}
		case "reason":
			if value.Kind() == slog.KindString {
				switch value.String() {
				case "upgrade_502", "vm_changed", "eligible", "accepted", "rejected", "network_error", "context_canceled", "session_denied":
					f.Reason = value.String()
				}
			}
		case "http_status":
			if value.Kind() == slog.KindInt64 && value.Int64() >= 100 && value.Int64() <= 599 {
				f.HTTPStatus = int(value.Int64())
			}
		case "attempt":
			if value.Kind() == slog.KindInt64 && value.Int64() >= 1 && value.Int64() <= 5 {
				f.Attempt = int(value.Int64())
			}
		case "err", "error":
			if err, ok := value.Any().(error); ok {
				*f = safeErrorFields(*f, err)
			}
		}
	}
}

func safeErrorFields(fields safeLogFields, err error) safeLogFields {
	if err == nil {
		return fields
	}
	switch muse.KindOf(err) {
	case muse.KindAuth:
		fields.ErrorKind = "auth"
	case muse.KindQuota:
		fields.ErrorKind = "quota"
	case muse.KindRateLimit:
		fields.ErrorKind = "rate_limit"
	case muse.KindBadRequest:
		fields.ErrorKind = "bad_request"
	case muse.KindRefusal:
		fields.ErrorKind = "refusal"
	default:
		fields.ErrorKind = "transient"
	}
	var handshake *hatch.HandshakeError
	if errors.As(err, &handshake) && handshake.Status >= 100 && handshake.Status <= 599 {
		fields.HandshakeHTTPStatus = handshake.Status
	}
	var noRetry *muse.NoRetry
	fields.OutcomeUnknown = errors.As(err, &noRetry)
	text := strings.ToLower(err.Error())
	patterns := []struct{ text, marker string }{
		{"/api/session", "session_endpoint"},
		{"/api/hatch/token", "token_endpoint"},
		{"/api/hatch/noise-notary-token", "notary_endpoint"},
		{"/api/hatch/vm/wake", "wake_endpoint"},
		{"vm 未能启动", "vm_start_failed"},
		{"vm 已停用", "vm_disabled"},
		{"未分配 vm", "vm_unassigned"},
		{"unknown vm", "unknown_vm_admission"},
		{"无法建立 hatch", "hatch_connect"},
		{"未返回 token", "token_missing"},
		{"未确认登录", "explicit_auth_denial"},
		{"拒绝请求", "explicit_request_denial"},
		{"返回错误", "explicit_provider_error"},
		{"网络错误", "site_network"},
		{"会话已失效", "session_expired"},
		{"会话未登录", "session_unauthenticated"},
		{"发送消息失败", "turn_send"},
		{"对话记录", "turn_history"},
		{"websocket", "websocket"},
		{"waiting for message 2", "noise_message2"},
		{"机密 vm", "confidential_vm_unsupported"},
		{"noise", "noise"},
		{"空回复", "empty_response"},
	}
	fields.ErrorMarkers = nil
	for _, pattern := range patterns {
		if strings.Contains(text, pattern.text) {
			fields.ErrorMarkers = append(fields.ErrorMarkers, pattern.marker)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(text, "timeout") || strings.Contains(text, "context deadline exceeded") {
		fields.ErrorMarkers = append(fields.ErrorMarkers, "timeout")
	}
	if errors.Is(err, context.Canceled) {
		fields.ErrorMarkers = append(fields.ErrorMarkers, "context_canceled")
	}
	if len(fields.ErrorMarkers) == 0 {
		fields.ErrorMarkers = []string{"unclassified"}
	}
	return fields
}

func writeSafeGatewayFailure(w io.Writer, operation string, elapsed time.Duration, err error) {
	writeSafeGatewayFailureForRequest(w, nil, operation, elapsed, err)
}

func writeSafeGatewayFailureForRequest(w io.Writer, r *http.Request, operation string, elapsed time.Duration, err error) {
	switch operation {
	case "chat", "image_generate", "video_generate":
	default:
		operation = "unclassified"
	}
	status, code, _ := classifyError(err)
	entry := struct {
		TimeUTC              string `json:"time_utc"`
		Event                string `json:"event"`
		Operation            string `json:"operation"`
		ElapsedMS            int64  `json:"elapsed_ms"`
		Status               int    `json:"response_status"`
		Code                 string `json:"response_code"`
		OperationTraceSHA256 string `json:"operation_trace_sha256,omitempty"`
		safeLogFields
	}{time.Now().UTC().Format(time.RFC3339Nano), "muse_gateway_request_failed", operation,
		elapsed.Milliseconds(), status, code, operationTraceSHA256(r), safeErrorFields(safeLogFields{}, err)}
	_ = json.NewEncoder(w).Encode(entry)
}

func operationTraceSHA256(r *http.Request) string {
	if r == nil || r.Header.Get("Idempotency-Key") == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("muse-operation-trace-v1\x00" + r.Header.Get("Idempotency-Key")))
	return hex.EncodeToString(sum[:])
}

func logGatewayFailure(operation string, elapsed time.Duration, err error) {
	writeSafeGatewayFailure(os.Stderr, operation, elapsed, err)
}

func logGatewayFailureForRequest(r *http.Request, operation string, elapsed time.Duration, err error) {
	writeSafeGatewayFailureForRequest(os.Stderr, r, operation, elapsed, err)
}
