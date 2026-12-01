package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

type chatClient interface {
	Chat(context.Context, *muse.Account, string, []muse.RefImage, func(string)) (*muse.ChatResult, error)
}

type chatFilesClient interface {
	ChatWithFiles(context.Context, *muse.Account, string, []muse.RefImage, []muse.Attachment, func(string)) (*muse.ChatResult, error)
}

type loginFunc func(context.Context, login.Options) (*login.Result, error)

type gateway struct {
	ctx                      context.Context
	key, csrf, proxy         string
	client                   chatClient
	login                    loginFunc
	mu                       sync.Mutex
	account                  *muse.Account
	creativeBindingID        string
	creativeWorkspaceID      string
	standaloneOwnerID        string
	state, stage, loginError string
	validationMethod         string
	identityVerified         bool
	loginDiagnostics         map[string]any
	loginCancel              context.CancelFunc
	otp                      chan string
	busy                     bool
	store                    snapshotStore
	storeMu                  sync.Mutex
	snapshot                 *login.SessionSnapshot
	sessionSaved             bool
	sessionStoreState        string
	resume                   resumeFunc
	expectedEmail            string
	media                    *mediaService
	creativeMu               sync.Mutex
	creativeValue            *creativeStore
}

func newGateway(ctx context.Context, key string, client chatClient, loginFn loginFunc, proxy string) *gateway {
	return &gateway{ctx: ctx, key: key, csrf: randomID(), proxy: proxy,
		client: client, login: loginFn, resume: login.ResumeSession, state: "authentication_required", sessionStoreState: "unconfigured"}
}

func randomID() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("secure random unavailable")
	}
	return hex.EncodeToString(b[:])
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+g.csrf+"'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	if !localRequest(r) {
		writeError(w, http.StatusForbidden, "local_only", "This gateway accepts loopback requests only.")
		return
	}
	if g.standaloneOwner(w, r) {
		return
	}
	if g.creativeRoutes(w, r) {
		return
	}
	if r.URL.Path == "/v1/videos" || strings.HasPrefix(r.URL.Path, "/v1/videos/") || r.URL.Path == "/v1/files" || strings.HasPrefix(r.URL.Path, "/v1/files/") || strings.HasPrefix(r.URL.Path, "/v1/images/") {
		g.mediaRoutes(w, r)
		return
	}
	switch r.URL.Path {
	case "/health":
		if !method(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "upstream": g.currentState()})
	case "/setup", "/setup/start", "/setup/otp", "/setup/status", "/setup/resume", "/setup/import-session", "/setup/key":
		g.setup(w, r)
	case "/v1/models", "/v1/chat/completions":
		if !g.authorized(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "invalid_api_key", "A valid local gateway API key is required.")
			return
		}
		if r.URL.Path == "/v1/models" {
			if !method(w, r, http.MethodGet) {
				return
			}
			data := []any{map[string]any{"id": modelName, "object": "model", "created": 0, "owned_by": "muse-consumer-account"}}
			if g.media != nil {
				for _, id := range []string{"muse-image", "muse-video"} {
					data = append(data, map[string]any{"id": id, "object": "model", "created": 0, "owned_by": "muse-consumer-account"})
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
			return
		}
		g.chat(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "Only the documented local setup and Chat Completions endpoints are available.")
	}
}

func localRequest(r *http.Request) bool {
	if r.Host != listenAddress && r.Host != "localhost:18688" {
		return false
	}
	if r.RemoteAddr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}

func (g *gateway) authorized(r *http.Request) bool {
	want := "Bearer " + g.key
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) == 1
}

func method(w http.ResponseWriter, r *http.Request, expected string) bool {
	if r.Method == expected {
		return true
	}
	w.Header().Set("Allow", expected)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Unsupported HTTP method.")
	return false
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func errorValue(code, message string) map[string]any {
	return map[string]any{"error": map[string]string{"type": "gateway_error", "code": code, "message": message}}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorValue(code, message))
}

func (g *gateway) currentState() string { g.mu.Lock(); defer g.mu.Unlock(); return g.state }

type chatRequest struct {
	Model       string             `json:"model"`
	Messages    []chatMessage      `json:"messages"`
	Stream      bool               `json:"stream"`
	Prompt      string             `json:"-"`
	Refs        []referenceSource  `json:"-"`
	Attachments []attachmentSource `json:"-"`
}

func decodeChat(w http.ResponseWriter, r *http.Request) (chatRequest, bool) {
	var req chatRequest
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_content_type", "Content-Type must be application/json.")
		return req, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMediaRequest)
	body, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		writeError(w, 400, "unsupported_request", "The request body exceeds the supported input limit.")
		return req, false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "unsupported_request", "Invalid JSON or unsupported field. Only model, messages and stream are accepted.")
		return req, false
	}
	if err := d.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "Exactly one JSON object is required.")
		return req, false
	}
	if err := normalizeChat(&req); err != nil {
		writeError(w, http.StatusBadRequest, "unsupported_request", "Use muse-default with text or supported user image/file/audio/video parts. Context roles must be system/developer/user/assistant with a final user message; tools and sampling controls are unsupported.")
		return req, false
	}
	if len(req.Refs) == 0 && len(req.Attachments) == 0 && len(body) > 64<<10 {
		writeError(w, 400, "unsupported_request", "Text-only request bodies are limited to 64 KiB.")
		return req, false
	}
	return req, true
}

func (g *gateway) chat(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	req, ok := decodeChat(w, r)
	if !ok {
		return
	}
	var refs []muse.RefImage
	var files []muse.Attachment
	var fileClient chatFilesClient
	if len(req.Attachments) > 0 {
		var supported bool
		fileClient, supported = g.client.(chatFilesClient)
		if !supported {
			writeError(w, http.StatusNotImplemented, "attachment_chat_unavailable", "The configured upstream client does not support inline-file chat.")
			return
		}
	}
	if len(req.Refs) > 0 || len(req.Attachments) > 0 {
		if g.media == nil {
			writeError(w, 503, "media_unavailable", "Media references are not configured.")
			return
		}
		var err error
		refs, err = g.media.resolveReferences(r.Context(), ownerHash(r), req.Refs)
		if err != nil {
			mediaError(w, err)
			return
		}
		attachments, err := g.media.resolveAttachments(r.Context(), ownerHash(r), req.Attachments)
		if err != nil {
			mediaError(w, err)
			return
		}
		total := 0
		for _, ref := range refs {
			total += len(ref.Data)
		}
		for _, attachment := range attachments {
			total += len(attachment.Data)
			files = append(files, muse.Attachment{Data: attachment.Data, Mime: attachment.Mime, Filename: attachment.Name})
		}
		if len(refs)+len(files) > muse.MaxRefImages || total > muse.MaxRefTotalBytes {
			mediaError(w, inputError("references_too_large"))
			return
		}
	}
	g.mu.Lock()
	if g.account == nil {
		g.mu.Unlock()
		writeError(w, http.StatusServiceUnavailable, "upstream_auth_required", "Complete the local /setup login first.")
		return
	}
	if g.busy {
		g.mu.Unlock()
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusTooManyRequests, "gateway_busy", "One request is already in progress; no upstream request was submitted.")
		return
	}
	g.busy = true
	account := g.account
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.busy = false; g.mu.Unlock() }()
	id, created := "chatcmpl-"+randomID(), time.Now().Unix()
	stream := &eventStream{w: w, id: id, created: created}
	var delta func(string)
	emitted := ""
	var emittedMu sync.Mutex
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if len(files) > 0 {
		w.Header().Set("X-Muse-Attachment-Mode", "inline-file")
	}
	stopKeepalive := func() {}
	if req.Stream {
		// Send headers and the assistant role before a cold connection or
		// buffered final answer can outlast an intermediary's idle timeout.
		stream.begin()
		if stream.failure() != nil {
			cancel()
			return
		}
		stopKeepalive = stream.keepalive(ctx, cancel, 15*time.Second)
		defer stopKeepalive()
		delta = func(text string) {
			emittedMu.Lock()
			defer emittedMu.Unlock()
			if text == "" || stream.failure() != nil {
				return
			}
			stream.chunk(map[string]string{"content": text}, nil)
			if stream.failure() != nil {
				cancel()
				return
			}
			emitted += text
		}
	}
	requestStarted := time.Now()
	var result *muse.ChatResult
	var err error
	if len(files) > 0 {
		result, err = fileClient.ChatWithFiles(ctx, account, req.Prompt, refs, files, delta)
	} else {
		result, err = g.client.Chat(ctx, account, req.Prompt, refs, delta)
	}
	// Join the sole heartbeat writer before emitting any terminal frames or
	// allowing ServeHTTP to return. Cancellation never leaves it behind.
	stopKeepalive()
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		logGatewayFailure("chat", time.Since(requestStarted), err)
		status, code, message := classifyError(err)
		if !req.Stream {
			w.Header().Set("X-Should-Retry", "false")
		}
		if muse.KindOf(err) == muse.KindAuth {
			g.mu.Lock()
			g.account = nil
			g.state = "authentication_required"
			g.mu.Unlock()
		}
		if !req.Stream {
			if after := muse.RetryAfterOf(err); after > 0 {
				w.Header().Set("Retry-After", fmt.Sprint(int(after.Seconds()+0.999)))
			}
			writeError(w, status, code, message)
		} else {
			stream.data(errorValue(code, message))
			stream.done()
		}
		return
	}
	if result == nil || result.Text == "" {
		if req.Stream {
			stream.data(errorValue("empty_upstream_response", "Upstream returned no final text; do not automatically replay."))
			stream.done()
		} else {
			w.Header().Set("X-Should-Retry", "false")
			writeError(w, http.StatusBadGateway, "empty_upstream_response", "Upstream returned no final text; do not automatically replay.")
		}
		return
	}
	if req.Stream {
		emittedMu.Lock()
		emittedText := emitted
		emittedMu.Unlock()
		if !strings.HasPrefix(result.Text, emittedText) {
			stream.data(errorValue("upstream_stream_changed", "Muse revised text already sent in the stream; the streamed text cannot be treated as a completed answer."))
			stream.done()
			return
		}
		if remaining := result.Text[len(emittedText):]; remaining != "" {
			stream.chunk(map[string]string{"content": remaining}, nil)
		}
		stream.chunk(map[string]string{}, "stop")
		stream.done()
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": modelName,
		"choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": result.Text}, "finish_reason": "stop"}},
	})
}

func classifyError(err error) (int, string, string) {
	var mismatch *muse.MediaTypeMismatch
	if errors.As(err, &mismatch) {
		return http.StatusConflict, "media_type_mismatch", mediaTypeMismatchMessage
	}
	var noRetry *muse.NoRetry
	if errors.As(err, &noRetry) {
		return http.StatusConflict, "upstream_state_unknown", "The task may already have reached Muse or produced output. No retry was made; do not automatically replay."
	}
	switch muse.KindOf(err) {
	case muse.KindAuth:
		return http.StatusServiceUnavailable, "upstream_auth_required", "Muse rejected the session. Complete /setup again."
	case muse.KindQuota:
		return http.StatusTooManyRequests, "upstream_quota_exhausted", "Muse account quota is unavailable. No automatic retry was made."
	case muse.KindRateLimit:
		return http.StatusTooManyRequests, "upstream_rate_limited", "Muse rate limited this request. No automatic retry was made."
	case muse.KindBadRequest:
		return http.StatusBadRequest, "upstream_invalid_request", "Muse rejected the input."
	case muse.KindRefusal:
		return http.StatusBadGateway, "upstream_refusal", "Muse did not provide the requested output."
	default:
		return http.StatusBadGateway, "upstream_error", "Muse request failed. No automatic retry was made; verify upstream state before resubmitting."
	}
}

type eventStream struct {
	mu       sync.Mutex // ResponseWriter and stream error state have one writer at a time.
	w        http.ResponseWriter
	id       string
	created  int64
	started  bool
	finished bool
	err      error
}

func (s *eventStream) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.finished || s.err != nil {
		return
	}
	s.w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	s.w.Header().Set("X-Accel-Buffering", "no")
	s.w.Header().Set("X-Should-Retry", "false")
	s.w.WriteHeader(http.StatusOK)
	s.started = true
	s.dataLocked(s.chunkValue(map[string]string{"role": "assistant"}, nil))
}
func (s *eventStream) data(value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataLocked(value)
}
func (s *eventStream) dataLocked(value any) {
	if s.err != nil || s.finished {
		return
	}
	b, err := json.Marshal(value)
	if err != nil {
		s.err = err
		return
	}
	_, s.err = fmt.Fprintf(s.w, "data: %s\n\n", b)
	if s.err == nil {
		s.err = http.NewResponseController(s.w).Flush()
	}
}
func (s *eventStream) chunk(delta any, finish any) {
	s.data(s.chunkValue(delta, finish))
}
func (s *eventStream) chunkValue(delta any, finish any) any {
	return map[string]any{"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": modelName,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
}
func (s *eventStream) done() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil || s.finished {
		return
	}
	s.finished = true
	_, s.err = io.WriteString(s.w, "data: [DONE]\n\n")
	if s.err == nil {
		s.err = http.NewResponseController(s.w).Flush()
	}
}

func (s *eventStream) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *eventStream) comment() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil || !s.started || s.finished {
		return
	}
	_, s.err = io.WriteString(s.w, ": keepalive\n\n")
	if s.err == nil {
		s.err = http.NewResponseController(s.w).Flush()
	}
}

func (s *eventStream) keepalive(ctx context.Context, cancel context.CancelFunc, interval time.Duration) func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				s.comment()
				if s.failure() != nil {
					cancel()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop) }); <-done }
}
