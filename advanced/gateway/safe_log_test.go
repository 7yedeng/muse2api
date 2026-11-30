package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/hatch"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

func readSafeLog(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var entry map[string]any
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("log must be one JSON object: %v", err)
	}
	return entry
}

func TestSafeSDKLogPreservesFailureMetadataWithoutSecrets(t *testing.T) {
	secret := "private-cookie-token-prompt-proxy"
	err := &muse.Error{Kind: muse.KindAuth, Msg: "/api/hatch/token " + secret,
		Err: &hatch.HandshakeError{Status: 403, Err: fmt.Errorf("https://private.example/?token=%s", secret)}}
	var out bytes.Buffer
	logger := slog.New(newSafeSDKHandler(&out))
	logger.Warn("连接 hatch 网关失败", "attempt", 1, "err", err, "cookie", secret,
		"url", secret, "proxy", secret, "prompt", secret, "history", secret)
	if strings.Contains(out.String(), secret) || strings.Contains(out.String(), "private.example") {
		t.Fatal("SDK log leaked private data")
	}
	entry := readSafeLog(t, out.Bytes())
	if entry["event"] != "muse_hatch_connect_failed" || entry["error_kind"] != "auth" || entry["handshake_http_status"] != float64(403) || entry["attempt"] != float64(1) {
		t.Fatal("SDK failure lost useful safe metadata")
	}
	markers, _ := json.Marshal(entry["error_markers"])
	if !strings.Contains(string(markers), "token_endpoint") {
		t.Fatal("bootstrap stage was lost")
	}
	for _, key := range []string{"err", "cookie", "url", "proxy", "prompt", "history"} {
		if _, present := entry[key]; present {
			t.Fatal("unsafe attribute name was retained")
		}
	}
}

func TestSafeRecoveryLogWhitelistsStageReasonAndMessages(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(newSafeSDKHandler(&out))
	logger.Info("muse_unknown_vm_recovery", "stage", "wake_response", "reason", "accepted", "http_status", 200,
		"vm_id", "must-not-appear", "endpoint_url", "must-not-appear")
	entry := readSafeLog(t, out.Bytes())
	if entry["stage"] != "wake_response" || entry["reason"] != "accepted" || entry["http_status"] != float64(200) || strings.Contains(out.String(), "must-not-appear") {
		t.Fatal("fixed recovery metadata was lost or unsafe values leaked")
	}
	out.Reset()
	logger.With("stage", "secret-stage", "reason", "secret-reason").WithGroup("secret-group").Warn("连接 hatch 网关失败", "attempt", 999999, "http_status", 999999)
	entry = readSafeLog(t, out.Bytes())
	for _, key := range []string{"stage", "reason", "attempt", "http_status"} {
		if _, present := entry[key]; present {
			t.Fatal("out-of-contract attribute was retained")
		}
	}
	if strings.Contains(out.String(), "secret-") {
		t.Fatal("inherited or group data leaked")
	}
	out.Reset()
	logger.Warn("unknown secret message", "err", errors.New("unknown secret error"))
	if out.Len() != 0 {
		t.Fatal("unrecognized SDK message was printed")
	}
}

func TestSafeGatewayLogKeepsResponseContractAndUnknownOutcome(t *testing.T) {
	secret := "do-not-output-private-response"
	err := &muse.NoRetry{Err: &muse.Error{Kind: muse.KindTransient, Msg: "发送消息失败 " + secret, Err: context.DeadlineExceeded}}
	var out bytes.Buffer
	writeSafeGatewayFailure(&out, "chat", 25*time.Millisecond, err)
	entry := readSafeLog(t, out.Bytes())
	status, code, _ := classifyError(err)
	if entry["response_status"] != float64(status) || entry["response_code"] != code || entry["outcome_unknown"] != true || entry["elapsed_ms"] != float64(25) {
		t.Fatal("request failure log changed or lost its response classification")
	}
	if strings.Contains(out.String(), secret) {
		t.Fatal("request failure log leaked private error")
	}
	out.Reset()
	writeSafeGatewayFailure(&out, secret, time.Second, errors.New(secret))
	if strings.Contains(out.String(), secret) || readSafeLog(t, out.Bytes())["operation"] != "unclassified" {
		t.Fatal("unexpected operation leaked")
	}
}

func TestSafeSDKLogSerializesConcurrentRecords(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(newSafeSDKHandler(&out))
	var group sync.WaitGroup
	for i := 0; i < 20; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			logger.Debug("muse_unknown_vm_recovery", "stage", "retry_connect", "reason", "accepted")
		}()
	}
	group.Wait()
	scanner := bufio.NewScanner(bytes.NewReader(out.Bytes()))
	count := 0
	for scanner.Scan() {
		if readSafeLog(t, scanner.Bytes())["event"] != "muse_unknown_vm_recovery" {
			t.Fatal("concurrent record was corrupted")
		}
		count++
	}
	if scanner.Err() != nil || count != 20 {
		t.Fatal("concurrent logs were dropped")
	}
}

func TestSafeGatewayRequestTraceHashesOnlyOperationKey(t *testing.T) {
	r := httptest.NewRequest("POST", "http://localhost/v1/images/generations", strings.NewReader("private-prompt"))
	r.Header.Set("Idempotency-Key", "private-operation-key")
	r.Header.Set("Authorization", "Bearer private-api-key")
	r.Header.Set("X-Muse-Owner", "private-owner")
	var out bytes.Buffer
	writeSafeGatewayFailureForRequest(&out, r, "image_generate", time.Millisecond, errors.New("private-error"))
	entry := readSafeLog(t, out.Bytes())
	sum := sha256.Sum256([]byte("muse-operation-trace-v1\x00private-operation-key"))
	if entry["operation_trace_sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatal("request trace does not match the shared versioned digest")
	}
	if strings.Contains(out.String(), "private-") {
		t.Fatal("request trace leaked a header, body or error")
	}
	r.Header.Del("Idempotency-Key")
	out.Reset()
	writeSafeGatewayFailureForRequest(&out, r, "image_generate", time.Millisecond, errors.New("private-error"))
	if _, present := readSafeLog(t, out.Bytes())["operation_trace_sha256"]; present {
		t.Fatal("request without an operation key acquired a trace")
	}
}
