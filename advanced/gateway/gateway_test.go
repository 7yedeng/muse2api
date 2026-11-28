package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

const testKey = "synthetic-local-key-for-tests-only"

type fakeChat struct {
	calls atomic.Int32
	fn    func(context.Context, func(string)) (*muse.ChatResult, error)
}

func (f *fakeChat) Chat(ctx context.Context, _ *muse.Account, _ string, _ []muse.RefImage, delta func(string)) (*muse.ChatResult, error) {
	f.calls.Add(1)
	if f.fn != nil {
		return f.fn(ctx, delta)
	}
	if delta != nil {
		delta("Hello ")
		delta("world")
	}
	return &muse.ChatResult{Text: "Hello world"}, nil
}

func fixture(t *testing.T, ready bool) (*gateway, *fakeChat) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := &fakeChat{}
	g := newGateway(ctx, testKey, client, func(context.Context, login.Options) (*login.Result, error) {
		return nil, errors.New("synthetic failure")
	}, "direct")
	if ready {
		g.account = &muse.Account{ID: "test"}
		g.state = "ready"
	}
	return g, client
}

func request(g *gateway, method, path, body string, auth bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+listenAddress+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Content-Type", "application/json")
	if auth {
		r.Header.Set("Authorization", "Bearer "+testKey)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestAuthenticationAndUnsupportedRequestsNeverCallUpstream(t *testing.T) {
	g, client := fixture(t, true)
	valid := `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`
	if got := request(g, "POST", "/v1/chat/completions", valid, false); got.Code != 401 {
		t.Fatalf("unauthorized status=%d", got.Code)
	}
	for _, body := range []string{
		`{"model":"muse-default","messages":[{"role":"user","content":"hello"}],"temperature":0}`,
		`{"model":"muse-default","messages":[{"role":"user","content":"hello"}],"tools":[]}`,
		`{"model":"other-model","messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"muse-default","messages":[{"role":"system","content":"hello"}]}`,
		`{"model":"muse-default","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"}]}`,
		`{"model":"muse-default","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":"unsupported"}]}]}`,
		valid + ` {}`,
	} {
		if got := request(g, "POST", "/v1/chat/completions", body, true); got.Code != 400 {
			t.Fatalf("unsupported status=%d body=%s", got.Code, got.Body.String())
		}
	}
	if client.calls.Load() != 0 {
		t.Fatal("invalid requests reached upstream")
	}
}

func TestLoginRequiredAndModels(t *testing.T) {
	g, client := fixture(t, false)
	res := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`, true)
	if res.Code != 503 || client.calls.Load() != 0 {
		t.Fatal("unauthenticated account reached upstream")
	}
	models := request(g, "GET", "/v1/models", "", true)
	if models.Code != 200 || !strings.Contains(models.Body.String(), modelName) {
		t.Fatal("missing truthful model alias")
	}
	if request(g, "GET", "/v1/models", "", false).Code != 401 {
		t.Fatal("models accepted missing key")
	}
}

func TestJSONAndSSECompleteWithoutInventedUsage(t *testing.T) {
	g, client := fixture(t, true)
	jsonResponse := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`, true)
	if jsonResponse.Code != 200 {
		t.Fatalf("status=%d", jsonResponse.Code)
	}
	var value map[string]any
	if err := json.Unmarshal(jsonResponse.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	if value["object"] != "chat.completion" || value["usage"] != nil || !strings.Contains(jsonResponse.Body.String(), "Hello world") {
		t.Fatal("bad completion envelope")
	}
	sse := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}],"stream":true}`, true)
	if sse.Code != 200 || !strings.HasPrefix(sse.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatal("bad SSE response")
	}
	var text, final string
	for _, frame := range strings.Split(sse.Body.String(), "\n\n") {
		if frame == "" {
			continue
		}
		data := strings.TrimPrefix(frame, "data: ")
		if data == "[DONE]" {
			final = data
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta        struct{ Content string }
				FinishReason *string `json:"finish_reason"`
			}
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatal(err)
		}
		text += chunk.Choices[0].Delta.Content
		if chunk.Choices[0].FinishReason != nil && *chunk.Choices[0].FinishReason != "stop" {
			t.Fatal("unexpected finish reason")
		}
	}
	if text != "Hello world" || final != "[DONE]" || !strings.Contains(sse.Body.String(), `"finish_reason":"stop"`) {
		t.Fatal("incomplete SSE")
	}
	if client.calls.Load() != 2 {
		t.Fatal("unexpected automatic request replay")
	}
}

func TestNoRetryAndMidStreamFailure(t *testing.T) {
	g, client := fixture(t, true)
	client.fn = func(_ context.Context, _ func(string)) (*muse.ChatResult, error) {
		return nil, &muse.NoRetry{Err: errors.New("synthetic-secret-cookie")}
	}
	res := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`, true)
	if res.Code != 409 || res.Header().Get("X-Should-Retry") != "false" || !strings.Contains(res.Body.String(), "upstream_state_unknown") || strings.Contains(res.Body.String(), "synthetic-secret") {
		t.Fatal("unknown task state was hidden or internal error leaked")
	}
	client.fn = func(_ context.Context, delta func(string)) (*muse.ChatResult, error) {
		delta("partial")
		return nil, &muse.NoRetry{Err: errors.New("synthetic-secret-cookie")}
	}
	sse := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}],"stream":true}`, true)
	if sse.Code != 200 || !strings.Contains(sse.Body.String(), "upstream_state_unknown") || !strings.Contains(sse.Body.String(), "[DONE]") || strings.Contains(sse.Body.String(), `"finish_reason":"stop"`) {
		t.Fatal("stream failure pretended success")
	}
	if client.calls.Load() != 2 {
		t.Fatal("NoRetry replayed")
	}
}

func TestSSEFinalTextReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, delta, final string
		success            bool
	}{
		{"append final tail", "Hello", "Hello world", true},
		{"reject rewritten prefix", "Old", "New answer", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, client := fixture(t, true)
			client.fn = func(_ context.Context, delta func(string)) (*muse.ChatResult, error) {
				delta(tc.delta)
				return &muse.ChatResult{Text: tc.final}, nil
			}
			res := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}],"stream":true}`, true)
			text := res.Body.String()
			if tc.success {
				if !strings.Contains(text, `"content":" world"`) || !strings.Contains(text, `"finish_reason":"stop"`) {
					t.Fatal("final suffix was silently dropped")
				}
			} else if !strings.Contains(text, "upstream_stream_changed") || strings.Contains(text, `"finish_reason":"stop"`) {
				t.Fatal("rewritten stream pretended success")
			}
			if !strings.HasSuffix(text, "data: [DONE]\n\n") {
				t.Fatal("missing DONE")
			}
		})
	}
}

func TestUpstreamErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"authentication", &muse.Error{Kind: muse.KindAuth, Msg: "synthetic-secret"}, 503, "upstream_auth_required"},
		{"quota", &muse.Error{Kind: muse.KindQuota, Msg: "synthetic-secret"}, 429, "upstream_quota_exhausted"},
		{"rate limit", &muse.Error{Kind: muse.KindRateLimit, Msg: "synthetic-secret", RetryAfter: 1500 * time.Millisecond}, 429, "upstream_rate_limited"},
		{"bad input", &muse.Error{Kind: muse.KindBadRequest, Msg: "synthetic-secret"}, 400, "upstream_invalid_request"},
		{"transient", errors.New("synthetic-secret"), 502, "upstream_error"},
		{"NoRetry wraps authentication", &muse.NoRetry{Err: &muse.Error{Kind: muse.KindAuth, Msg: "synthetic-secret"}}, 409, "upstream_state_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, client := fixture(t, true)
			client.fn = func(context.Context, func(string)) (*muse.ChatResult, error) { return nil, tc.err }
			res := request(g, "POST", "/v1/chat/completions", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`, true)
			if res.Code != tc.status || !strings.Contains(res.Body.String(), tc.code) || res.Header().Get("X-Should-Retry") != "false" || strings.Contains(res.Body.String(), "synthetic-secret") {
				t.Fatalf("unexpected safe error: status=%d body=%s", res.Code, res.Body.String())
			}
			if client.calls.Load() != 1 {
				t.Fatal("error was automatically retried")
			}
			if muse.KindOf(tc.err) == muse.KindAuth && g.currentState() != "authentication_required" {
				t.Fatal("rejected session retained")
			}
		})
	}
}

func TestSingleConcurrencyAndHostBoundary(t *testing.T) {
	g, client := fixture(t, true)
	started, release := make(chan struct{}), make(chan struct{})
	client.fn = func(ctx context.Context, _ func(string)) (*muse.ChatResult, error) {
		close(started)
		select {
		case <-release:
			return &muse.ChatResult{Text: "done"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	body := `{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`
	done := make(chan struct{})
	go func() { defer close(done); request(g, "POST", "/v1/chat/completions", body, true) }()
	<-started
	if res := request(g, "POST", "/v1/chat/completions", body, true); res.Code != 429 {
		t.Fatal("second request not rejected")
	}
	close(release)
	<-done
	if client.calls.Load() != 1 {
		t.Fatal("concurrency reached upstream")
	}
	r := httptest.NewRequest("GET", "http://evil.example:18688/health", nil)
	r.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("DNS rebinding host accepted")
	}
}

func setupPost(g *gateway, path string, form url.Values, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://"+listenAddress+path, strings.NewReader(form.Encode()))
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func waitState(t *testing.T, g *gateway, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if g.currentState() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("state=%s want=%s", g.currentState(), want)
}

func TestSetupCSRFOTPAndSecretRedaction(t *testing.T) {
	g, _ := fixture(t, false)
	var received string
	g.login = func(ctx context.Context, opts login.Options) (*login.Result, error) {
		if opts.ValidationMode != "session" {
			t.Error("local login did not preselect session endpoint validation")
		}
		code, err := opts.GetOTP(ctx, time.Now())
		if err != nil {
			return nil, err
		}
		received = code
		return &login.Result{Email: opts.Email, ValidationMethod: "session_endpoint", Cookies: map[string]string{"hatch_sess": "synthetic-cookie"}}, nil
	}
	form := url.Values{"email": {"synthetic@example.com"}, "csrf": {g.csrf}}
	if setupPost(g, "/setup/start", form, "http://evil.example").Code != 403 {
		t.Fatal("cross origin login accepted")
	}
	bad := url.Values{"email": {"synthetic@example.com"}}
	if setupPost(g, "/setup/start", bad, "http://"+listenAddress).Code != 403 {
		t.Fatal("missing csrf accepted")
	}
	if setupPost(g, "/setup/start", form, "http://"+listenAddress).Code != 202 {
		t.Fatal("OTP login did not start")
	}
	waitState(t, g, "awaiting_otp")
	if setupPost(g, "/setup/otp", url.Values{"csrf": {g.csrf}, "otp": {"123456"}}, "http://"+listenAddress).Code != 202 {
		t.Fatal("OTP not accepted")
	}
	waitState(t, g, "ready")
	g.mu.Lock()
	gotCode := received
	g.mu.Unlock()
	if gotCode != "123456" {
		t.Fatal("OTP callback did not receive code")
	}
	status := request(g, "GET", "/setup/status", "", false).Body.String()
	for _, secret := range []string{"synthetic@example.com", "123456", "synthetic-cookie"} {
		if strings.Contains(status, secret) {
			t.Fatal("setup status exposed credential")
		}
	}
	if setupPost(g, "/setup/otp", url.Values{"csrf": {g.csrf}, "otp": {"123456"}}, "http://"+listenAddress).Code != 409 {
		t.Fatal("OTP accepted after login")
	}
}

func TestCookieRotationCopiesSnapshot(t *testing.T) {
	g, _ := fixture(t, true)
	old := g.account
	cookies := map[string]string{"hatch_sess": "new"}
	g.rotateCookies("test", cookies, map[string]int64{"hatch_sess": 123})
	cookies["hatch_sess"] = "changed"
	if g.account == old || g.account.Cookies["hatch_sess"] != "new" || len(old.Cookies) != 0 {
		t.Fatal("rotation mutated or retained caller snapshot")
	}
}

func TestSafeManualLoginDiagnosticsShowOnlyFixedLabels(t *testing.T) {
	err := &login.Error{Code: "manual_intervention", Stage: "manual_intervention", PreviousStage: "confirming", Reason: "http_redirect", HTTPStatus: 302, Err: errors.New("diagnostic-secret")}
	text := safeLoginError(err)
	for _, want := range []string{"stage=confirming", "cause=http_redirect", "http_status=302"} {
		if !strings.Contains(text, want) {
			t.Fatal("missing safe diagnostic label")
		}
	}
	if strings.Contains(text, "diagnostic-secret") {
		t.Fatal("nested login error leaked")
	}
	err.PreviousStage, err.Reason, err.GateField, err.GateMarker = "diagnostic-secret", "diagnostic-secret", "diagnostic-secret", "diagnostic-secret"
	err.HTTPStatus = 999999
	text = safeLoginError(err)
	if strings.Contains(text, "diagnostic-secret") || strings.Contains(text, "999999") || !strings.Contains(text, "cause=unknown") {
		t.Fatal("unknown diagnostic labels were not sanitized")
	}
}

func TestInvalidSetupValidationModeDoesNotStartLogin(t *testing.T) {
	g, _ := fixture(t, false)
	var calls atomic.Int32
	g.login = func(context.Context, login.Options) (*login.Result, error) {
		calls.Add(1)
		return nil, errors.New("must not run")
	}
	res := setupPost(g, "/setup/start", url.Values{"email": {"synthetic@example.com"}, "csrf": {g.csrf}, "validation_mode": {"invalid-mode"}}, "http://"+listenAddress)
	if res.Code != 400 || calls.Load() != 0 || g.currentState() != "authentication_required" {
		t.Fatal("invalid mode was ignored or started login")
	}
}

func TestStructuredLoginDiagnosticsOnlyExposeSafeEvidence(t *testing.T) {
	err := &login.Error{Code: "upstream_error", Stage: "session_check", HTTPStatus: 403, ResponseKind: "html", ErrorCategory: "forbidden",
		CookiesPresent: map[string]bool{"hatch_sess": true, "hatch_native_auth_device": false, "diagnostic-secret": true},
		Trace:          []login.TraceEvent{{Stage: "session_check", Event: "request", Method: "GET", TargetClass: "muse", HTTPStatus: 403}, {Stage: "diagnostic-secret", Event: "diagnostic-secret", Method: "diagnostic-secret", TargetClass: "diagnostic-secret", HTTPStatus: 999999}}}
	value := safeLoginDiagnostics(err)
	encoded, _ := json.Marshal(value)
	if strings.Contains(string(encoded), "diagnostic-secret") || strings.Contains(string(encoded), "999999") || value["response_kind"] != "html" || value["error_category"] != "forbidden" {
		t.Fatal("structured diagnostic leaked unknown data or lost safe response evidence")
	}
	if presence, ok := value["cookies_present"].(map[string]bool); !ok || len(presence) != 3 || !presence["hatch_sess"] {
		t.Fatal("cookie name-only evidence lost")
	}
}
