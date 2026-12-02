package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

var setupPage = template.Must(template.New("setup").Parse(`<!doctype html>
<html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Muse 本机登录</title>
<style>body{font:16px system-ui;margin:3rem auto;max-width:36rem;padding:0 1rem;line-height:1.6}label{display:block;margin-top:1rem}input,button{font:inherit;padding:.5rem}input{box-sizing:border-box;width:100%}button{margin-top:1rem}pre{white-space:pre-wrap;background:#eee;padding:1rem}small{color:#555}</style>
<h1>Muse 本机 API 登录</h1>
<p>仅用于本人已有账号。会话使用本机配置的 AES-GCM 密钥加密保存，目录通过操作系统权限保护；请以 session_saved=true 为保存成功依据。重启后会重新校验已保存会话，校验通过后 API 可用。</p>
<p>Base URL：<code>http://{{.Host}}/v1</code><br>模型：<code>muse-default</code></p>
<button id="copy-key" type="button">复制 API Key</button>
<span id="key-feedback" role="status"></span>
<label id="key-fallback" hidden>本机 API Key（复制失败时选中后手动复制）<input id="api-key" type="password" readonly autocomplete="off"></label>
<form id="start" method="post" action="/setup/start">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<input type="hidden" name="validation_mode" value="session">
<label>登录邮箱 <input name="email" type="email" autocomplete="username" value="{{.Email}}" required maxlength="254"></label>
<label>密码（留空则发送邮箱验证码）<input name="password" type="password" autocomplete="off" maxlength="4096"></label>
<button>开始登录</button></form>
<form id="otp" method="post" action="/setup/otp">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>本次邮件验证码 <input name="otp" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{4,16}" required maxlength="16"></label>
<button>提交验证码</button></form>
<form id="import" method="post" action="/setup/import-session">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Muse 登录会话 <input name="cookie" type="password" autocomplete="off" required maxlength="32768"></label>
<button>导入并验证</button></form>
<pre id="status" role="status">正在读取状态…</pre>
<small>状态不包含 API Key、密码或 Cookie。会话有效期仍以上游实际校验为准。</small>
<script nonce="{{.CSRF}}">
const statusNode=document.querySelector('#status');
document.querySelector('#copy-key').addEventListener('click',async()=>{const button=document.querySelector('#copy-key'),feedback=document.querySelector('#key-feedback'),fallback=document.querySelector('#key-fallback'),field=document.querySelector('#api-key');button.disabled=true;field.value='';fallback.hidden=true;try{const csrf=document.querySelector('input[name=csrf]').value;const r=await fetch('/setup/key',{method:'POST',body:new URLSearchParams({csrf}),cache:'no-store'});if(!r.ok)throw new Error('local key request failed');const value=await r.json();try{await navigator.clipboard.writeText(value.api_key);feedback.textContent='已复制'}catch{field.value=value.api_key;fallback.hidden=false;field.focus();field.select();feedback.textContent='请在下方密码框中手动复制'}}catch{feedback.textContent='本机密钥读取失败，请刷新页面后重试'}finally{button.disabled=false}});
async function refresh(){try{const r=await fetch('/setup/status',{cache:'no-store'});statusNode.textContent=JSON.stringify(await r.json(),null,2)}catch{statusNode.textContent='无法连接本机服务'}}
for(const id of ['start','otp','import']){const f=document.getElementById(id);f.addEventListener('submit',async e=>{e.preventDefault();const body=new URLSearchParams(new FormData(f));f.querySelectorAll('input[type=password],input[name=otp]').forEach(x=>x.value='');const button=f.querySelector('button');button.disabled=true;try{const r=await fetch(f.action,{method:'POST',body,cache:'no-store'});const data=await r.json();if(!r.ok)statusNode.textContent=JSON.stringify(data,null,2);else await refresh()}catch{statusNode.textContent='本机请求失败'}finally{button.disabled=false}})}
refresh();setInterval(refresh,1500);
</script></html>`))

func (g *gateway) setup(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/setup":
		if !method(w, r, http.MethodGet) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = setupPage.Execute(w, struct{ CSRF, Email, Host string }{CSRF: g.csrf, Email: g.expectedEmail, Host: r.Host})
	case "/setup/status":
		if !method(w, r, http.MethodGet) {
			return
		}
		g.mu.Lock()
		value := map[string]any{"state": g.state, "stage": g.stage, "error": g.loginError,
			"validation_method": g.validationMethod, "identity_verified": g.identityVerified, "diagnostics": g.loginDiagnostics,
			"session_saved": g.sessionSaved, "session_store_state": g.sessionStoreState, "session_available": g.snapshot != nil,
			"request_in_flight": g.busy}
		g.mu.Unlock()
		writeJSON(w, http.StatusOK, value)
	case "/setup/start", "/setup/otp", "/setup/resume", "/setup/import-session", "/setup/key":
		if !method(w, r, http.MethodPost) || !g.parseSetup(w, r) {
			return
		}
		if r.URL.Path == "/setup/key" {
			if r.Header.Get("Origin") != "http://"+r.Host {
				writeError(w, http.StatusForbidden, "invalid_origin", "Use the local setup page to copy the API key.")
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"api_key": g.key})
			return
		}
		if r.URL.Path == "/setup/import-session" {
			g.importSession(w, r)
			return
		}
		if r.URL.Path == "/setup/start" {
			mode := r.PostForm.Get("validation_mode")
			if mode == "" {
				mode = "session"
			}
			if err := g.startLoginMode(r.PostForm.Get("email"), r.PostForm.Get("password"), mode); err != nil {
				writeError(w, http.StatusBadRequest, "login_not_started", err.Error())
				return
			}
			writeJSON(w, http.StatusAccepted, map[string]string{"state": "logging_in"})
			return
		}
		if r.URL.Path == "/setup/resume" {
			g.mu.Lock()
			snapshot := cloneSnapshot(g.snapshot)
			g.mu.Unlock()
			if snapshot == nil || !g.startResume(snapshot) {
				writeError(w, http.StatusConflict, "session_resume_unavailable", "No retained session is available, or another operation is in progress.")
				return
			}
			writeJSON(w, http.StatusAccepted, map[string]string{"state": "checking_session"})
			return
		}
		code := strings.TrimSpace(r.PostForm.Get("otp"))
		if len(code) < 4 || len(code) > 16 || strings.IndexFunc(code, func(c rune) bool { return c < '0' || c > '9' }) >= 0 {
			writeError(w, http.StatusBadRequest, "invalid_otp", "Enter the 4–16 digit code for this login attempt.")
			return
		}
		g.mu.Lock()
		if g.state != "awaiting_otp" || g.otp == nil {
			g.mu.Unlock()
			writeError(w, http.StatusConflict, "otp_not_requested", "No active login is waiting for a code.")
			return
		}
		select {
		case g.otp <- code:
			g.state = "logging_in"
			g.mu.Unlock()
			writeJSON(w, http.StatusAccepted, map[string]string{"state": "logging_in"})
		default:
			g.mu.Unlock()
			writeError(w, http.StatusConflict, "otp_already_submitted", "A code was already submitted for this login attempt.")
		}
	}
}

func (g *gateway) parseSetup(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if (origin != "" && origin != "http://"+r.Host) || r.Header.Get("Sec-Fetch-Site") == "cross-site" || r.URL.RawQuery != "" {
		writeError(w, http.StatusForbidden, "invalid_origin", "Use the local setup page to submit credentials.")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_content_type", "Use the local setup form.")
		return false
	}
	limit := int64(8 << 10)
	if r.URL.Path == "/setup/import-session" {
		limit = 64 << 10
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(g.csrf)) != 1 {
		writeError(w, http.StatusForbidden, "invalid_csrf", "Reload the local setup page and submit again.")
		return false
	}
	return true
}

func (g *gateway) importSession(w http.ResponseWriter, r *http.Request) {
	if g.expectedEmail == "" {
		writeError(w, http.StatusConflict, "expected_account_required", "Configure the target account before importing a Muse session.")
		return
	}
	raw := r.PostForm.Get("cookie")
	if raw == "" || len(raw) > 32<<10 || strings.ContainsAny(raw, "\r\n") {
		writeError(w, http.StatusBadRequest, "invalid_session_cookie", "Provide only the required Muse session cookies within the size limit.")
		return
	}
	parsed := (&http.Request{Header: http.Header{"Cookie": []string{raw}}}).Cookies()
	values := map[string]string{}
	parts := strings.Split(raw, ";")
	if len(parsed) != len(parts) {
		writeError(w, http.StatusBadRequest, "invalid_session_cookie", "The Muse session format is invalid.")
		return
	}
	for _, cookie := range parsed {
		if (cookie.Name != "hatch_sess" && cookie.Name != "hatch_vml") || values[cookie.Name] != "" || cookie.Value == "" || cookie.Valid() != nil {
			writeError(w, http.StatusBadRequest, "invalid_session_cookie", "Only one hatch_sess and an optional hatch_vml are accepted.")
			return
		}
		values[cookie.Name] = cookie.Value
	}
	if values["hatch_sess"] == "" {
		writeError(w, http.StatusBadRequest, "invalid_session_cookie", "A Muse session cookie is required.")
		return
	}
	snapshot := &login.SessionSnapshot{Email: g.expectedEmail, Cookies: values, CookieExpires: map[string]int64{}, IdentityVerified: false}
	if !g.startResumeWithStore(snapshot, true) {
		writeError(w, http.StatusConflict, "session_import_busy", "Wait for the active request or login to finish.")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": "checking_session"})
}

func (g *gateway) startLogin(email, password string) error {
	return g.startLoginMode(email, password, "session")
}

func (g *gateway) startLoginMode(email, password, mode string) error {
	if mode != "native" && mode != "session" {
		return errors.New("Validation mode must be native or session; no login was started.")
	}
	normalized, err := login.NormalizeEmail(email)
	if err != nil || len(password) > 4096 {
		return errors.New("Check the email address and password length locally.")
	}
	if g.expectedEmail != "" && normalized != g.expectedEmail {
		return errors.New("The account does not match this trial's configured target; no login was started.")
	}
	g.mu.Lock()
	if g.busy || g.loginCancel != nil {
		g.mu.Unlock()
		return errors.New("A request or login is already in progress; wait for it to finish.")
	}
	if g.snapshot != nil && g.snapshot.Email != normalized {
		g.snapshot = nil
		g.sessionSaved = false
		g.sessionStoreState = "account_changed"
	}
	ctx, cancel := context.WithTimeout(g.ctx, 4*time.Minute)
	g.loginCancel = cancel
	g.otp = make(chan string, 1)
	codeChannel := g.otp
	g.state, g.stage, g.loginError, g.account = "logging_in", "starting", "", nil
	g.validationMethod = "session_endpoint"
	if mode == "native" {
		g.validationMethod = "native_auth_check"
	}
	g.identityVerified, g.loginDiagnostics = false, nil
	g.mu.Unlock()
	go func() {
		defer cancel()
		opts := login.Options{Email: normalized, Password: password, Proxy: g.proxy, Timeout: 4 * time.Minute, ValidationMode: mode,
			OnStage:           func(stage string) { g.mu.Lock(); g.stage = stage; g.mu.Unlock() },
			OnSessionObtained: g.captureSnapshot,
		}
		if password == "" {
			opts.GetOTP = func(ctx context.Context, _ time.Time) (string, error) {
				g.mu.Lock()
				g.state = "awaiting_otp"
				g.mu.Unlock()
				select {
				case code := <-codeChannel:
					return code, nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
		}
		result, err := g.login(ctx, opts)
		opts.Password, password = "", ""
		g.mu.Lock()
		g.loginCancel, g.otp = nil, nil
		if err != nil || result == nil || result.Cookies["hatch_sess"] == "" {
			g.state, g.loginError = "login_failed", safeLoginError(err)
			g.loginDiagnostics = safeLoginDiagnostics(err)
			g.mu.Unlock()
			return
		}
		g.account = &muse.Account{ID: "local-" + randomID(), Cookies: cloneMap(result.Cookies), CookieExpires: cloneMap(result.CookieExpires), Proxy: g.proxy}
		g.creativeBindingID = creativeWorkspaceBinding(result)
		g.creativeWorkspaceID = result.WorkspaceID
		g.state, g.stage, g.loginError = "ready", "authenticated", ""
		g.identityVerified = result.IdentityVerified
		g.validationMethod = safeLoginLabel(result.ValidationMethod, "session_endpoint", "native_auth_check")
		g.mu.Unlock()
		g.captureSnapshot(snapshotFromResult(result))
	}()
	return nil
}

func safeLoginError(err error) string {
	var loginErr *login.Error
	if errors.As(err, &loginErr) {
		if loginErr.Code == "manual_intervention" {
			messages := map[string]string{
				"account_state_gate":                   "登录协议遇到尚未完成的账号状态，已停止",
				"initial_navigation_rejected":          "登录首页未返回预期的同源页面，已停止",
				"meta_handoff_not_supported":           "当前站点配置不支持 Meta 会话交接，已停止",
				"meta_handoff_http_error":              "Meta 会话交接返回失败，已停止",
				"request_target_disallowed":            "登录请求目标不在允许范围内，已停止",
				"http_redirect":                        "登录接口返回重定向，SDK 按现有门控规则停止",
				"http_forbidden":                       "登录接口返回 403，需要核对官网验证状态或请求限制",
				"redirect_limit":                       "登录交接跳转次数达到上限，已停止",
				"redirect_missing_location":            "登录交接缺少跳转目标，已停止",
				"redirect_disallowed":                  "登录交接的跳转目标不在允许范围内，已停止",
				"redirect_sensitive_body_cross_origin": "登录交接要求跨来源重放认证内容，已停止且未发送内容",
				"gate_marker":                          "登录服务返回验证或同意门控标记，已停止",
				"registration_state_gate":              "登录服务提示仍有账号状态步骤，已停止",
				"required_boolean":                     "登录服务提示仍有账号设置或验证步骤，已停止",
			}
			reason, message := loginErr.Reason, messages[loginErr.Reason]
			if message == "" {
				reason, message = "unknown", "登录协议需要人工核对官网状态，已停止"
			}
			stage := safeLoginStage(loginErr.PreviousStage)
			status := loginErr.HTTPStatus
			if status < 100 || status > 599 {
				status = 0
			}
			detail := ""
			field := safeLoginLabel(loginErr.GateField, "error", "code", "error_code", "type", "checkpoint_url", "registration_state", "requires_age_verification", "requires_consent", "requires_name", "reactivation_required")
			marker := safeLoginLabel(loginErr.GateMarker, "captcha", "checkpoint", "consent_required", "age_verification", "challenge_required", "checkpoint_url", "ntp_upsell", "required", "blocked", "true")
			if field != "unknown" {
				detail += ", field=" + field
			}
			if marker != "unknown" {
				detail += ", marker=" + marker
			}
			return fmt.Sprintf("%s（stage=%s, code=manual_intervention, cause=%s, http_status=%d%s）。", message, stage, reason, status, detail)
		}
		status := loginErr.HTTPStatus
		if status < 100 || status > 599 {
			status = 0
		}
		return fmt.Sprintf("登录步骤 %s 失败（code=%s, http_status=%d）。", safeLoginStage(loginErr.Stage), safeLoginCode(loginErr.Code), status)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "Login expired or was canceled; start a new login."
	}
	return "Login did not complete. Check the account, network and any required verification on the official Muse site."
}

func safeLoginStage(stage string) string {
	return safeLoginLabel(stage, "initializing", "sending_otp", "waiting_otp", "confirming", "verifying", "save_account", "auth_check", "session_check", "completed", "checking_account", "encrypting_password", "confirming_password", "manual_intervention", "resuming")
}

func safeLoginCode(code string) string {
	return safeLoginLabel(code, "manual_intervention", "session_not_authenticated", "session_not_assigned", "missing_vm_id", "missing_session_cookie", "session_explicitly_unauthenticated", "invalid_authenticated_field", "unexpected_session_status", "identity_mismatch", "upstream_error", "network_error", "read_failed", "response_too_large", "invalid_snapshot", "invalid_proxy", "random_source_failed", "missing_csrf", "invalid_otp", "otp_not_confirmed_sent", "otp_unavailable", "password_unavailable", "password_state_unrecognized", "invalid_target", "invalid_request", "invalid_payload")
}

func safeLoginDiagnostics(err error) map[string]any {
	var diagnostic *login.Error
	if !errors.As(err, &diagnostic) {
		return nil
	}
	stage := diagnostic.PreviousStage
	if stage == "" {
		stage = diagnostic.Stage
	}
	status := diagnostic.HTTPStatus
	if status < 100 || status > 599 {
		status = 0
	}
	presence := map[string]bool{}
	for _, name := range []string{"hatch_sess", "hatch_native_auth_device", "hatch_vml"} {
		presence[name] = diagnostic.CookiesPresent[name]
	}
	trace := []map[string]any{}
	events := diagnostic.Trace
	if len(events) > 24 {
		events = events[len(events)-24:]
	}
	for _, event := range events {
		code := event.HTTPStatus
		if code < 100 || code > 599 {
			code = 0
		}
		trace = append(trace, map[string]any{"stage": safeLoginStage(event.Stage),
			"event":        safeLoginLabel(event.Event, "request", "redirect", "redirect_blocked"),
			"method":       safeLoginLabel(event.Method, "GET", "POST", "HEAD"),
			"target_class": safeLoginLabel(event.TargetClass, "muse", "auth_muse", "auth_meta", "facebook", "instagram", "other"), "http_status": code})
	}
	return map[string]any{"stage": safeLoginStage(stage), "code": safeLoginCode(diagnostic.Code), "http_status": status,
		"session_status": safeLoginLabel(diagnostic.SessionStatus, "assigned", "unassigned", "pending", "initializing", "not_authenticated", "unauthenticated", "logged_out", "expired", "suspended", "blocked", "disabled", "loading", "error", "unknown", "absent"),
		"has_vm_id":      diagnostic.HasVMID, "explicit_authenticated_state": safeLoginLabel(diagnostic.ExplicitAuthenticatedState, "true", "false", "absent", "invalid"),
		"registration_state": safeRegistrationState(diagnostic.RegistrationState),
		"response_kind":      safeLoginLabel(diagnostic.ResponseKind, "json", "html", "empty", "unknown"),
		"error_category":     safeLoginLabel(diagnostic.ErrorCategory, "csrf", "session_missing", "invalid_session", "forbidden", "captcha", "unknown"),
		"cookies_present":    presence, "trace": trace}
}

func safeRegistrationState(state string) string {
	if len(state) < 1 || len(state) > 48 {
		return "unknown"
	}
	for _, letter := range state {
		if letter != '_' && (letter < 'a' || letter > 'z') {
			return "unknown"
		}
	}
	return state
}

func safeLoginLabel(value string, allowed ...string) string {
	for _, label := range allowed {
		if value == label {
			return label
		}
	}
	return "unknown"
}

func cloneMap[V any](src map[string]V) map[string]V {
	dst := make(map[string]V, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func (g *gateway) rotateCookies(id string, cookies map[string]string, expires map[string]int64) {
	g.mu.Lock()
	if g.account == nil || g.account.ID != id {
		g.mu.Unlock()
		return
	}
	old := *g.account
	old.Cookies, old.CookieExpires = cloneMap(cookies), cloneMap(expires)
	g.account = &old
	snapshot := cloneSnapshot(g.snapshot)
	if snapshot != nil {
		snapshot.Cookies = cloneMap(cookies)
		snapshot.CookieExpires = cloneMap(expires)
	}
	g.mu.Unlock()
	if snapshot != nil {
		g.captureSnapshot(snapshot)
	}
}
