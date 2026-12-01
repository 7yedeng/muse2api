package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

func assertNoCreativeLogSecrets(t *testing.T, data []byte, extra ...string) {
	t.Helper()
	secrets := append([]string{"sentinel-prompt", "sentinel-token", "sentinel-sid", "sentinel-ack", "sentinel-owner", "private.example", "private-output"}, extra...)
	for _, secret := range secrets {
		if secret != "" && bytes.Contains(data, []byte(secret)) {
			t.Fatalf("native failure log leaked a private sentinel")
		}
	}
}

func TestSafeCreativeFailureRetainsCauseAndOpaqueIdentity(t *testing.T) {
	op := &creativeTurn{ID: "mtu-" + strings.Repeat("1", 48), Conversation: "mcv-" + strings.Repeat("2", 48), Kind: "image",
		Owner: "sentinel-owner", MessageID: "sentinel-ack", PreviousMessage: "sentinel-sid", Endpoint: "https://private.example/?token=sentinel-token"}
	for _, test := range []struct {
		name string
		kind muse.Kind
	}{
		{"auth", muse.KindAuth}, {"quota", muse.KindQuota}, {"rate_limit", muse.KindRateLimit}, {"transient", muse.KindTransient},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := &muse.NoRetry{Err: &muse.Error{Kind: test.kind,
				Msg: "读取对话记录失败 sentinel-prompt sentinel-token sentinel-sid https://private.example/", Err: context.DeadlineExceeded}}
			var out bytes.Buffer
			writeSafeCreativeFailure(&out, op, true, 25*time.Millisecond, "unknown", "upstream_state_unknown", "sdk_error", "", err)
			entry := readSafeLog(t, out.Bytes())
			assertNoCreativeLogSecrets(t, out.Bytes())
			if entry["event"] != "muse_gateway_creative_failed" || entry["turn_id"] != op.ID || entry["conversation_id"] != op.Conversation || entry["kind"] != "image" || entry["phase"] != "recover" {
				t.Fatal("native failure lost its public operation identity")
			}
			if entry["terminal_state"] != "unknown" || entry["terminal_code"] != "upstream_state_unknown" || entry["cause_status"] != float64(409) || entry["cause_code"] != "upstream_state_unknown" || entry["error_kind"] != test.name || entry["outcome_unknown"] != true || entry["elapsed_ms"] != float64(25) || entry["reason"] != "sdk_error" {
				t.Fatal("native failure lost terminal contract or nested SDK cause")
			}
			markers := fmt.Sprint(entry["error_markers"])
			if !strings.Contains(markers, "turn_history") || !strings.Contains(markers, "timeout") {
				t.Fatal("native unknown lost its safe history/deadline cause markers")
			}
		})
	}
}

func TestSafeCreativeFailureRejectsUnboundedMetadata(t *testing.T) {
	op := &creativeTurn{ID: "sentinel-token", Conversation: "sentinel-sid", Kind: "sentinel-prompt", Owner: "sentinel-owner"}
	var out bytes.Buffer
	writeSafeCreativeFailure(&out, op, false, time.Second, "sentinel-token", "sentinel-token", "sentinel-prompt", "secret-clip.mp4", errors.New("sentinel-token https://private.example/"))
	entry := readSafeLog(t, out.Bytes())
	assertNoCreativeLogSecrets(t, out.Bytes())
	if entry["phase"] != "generate" || entry["kind"] != "unclassified" || entry["reason"] != "unclassified" || entry["terminal_state"] != "unclassified" || entry["terminal_code"] != "unclassified" || entry["observed_kind"] != nil || bytes.Contains(out.Bytes(), []byte("secret-clip")) {
		t.Fatal("out-of-contract metadata was not classified safely")
	}
	for _, key := range []string{"turn_id", "conversation_id", "owner", "native_sid", "native_message_id", "prompt", "url", "err", "error"} {
		if _, exists := entry[key]; exists {
			t.Fatal("untrusted identity or unsafe field was emitted")
		}
	}
}

// These tests call the production dispatcher with fake SDKs and local stores;
// they do not open a network listener or make HTTP, login or model requests.
func nativeLogFixture(t *testing.T) (*gateway, *fakeMediaClient, *creativeTurn, string) {
	t.Helper()
	g, client, _ := newCreativeFixture(t)
	owner, binding := "sentinel-owner", g.creativeBindingFor(g.account)
	c, err := g.creativeState().create(owner, binding, "native-log", "project", "sentinel-prompt", "project-key", "project-fingerprint")
	if err != nil {
		t.Fatal(err)
	}
	op, err := g.creativeState().reserve(owner, c.ID, binding, "turn-key", "turn-fingerprint", "/v1/images/generations", "image", 0, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.creativeState().running(owner, op.ID, false); err != nil {
		t.Fatal(err)
	}
	return g, client, op, c.NativeSID
}

func captureNativeFailureLog(t *testing.T, call func()) []byte {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = writer
	defer func() {
		os.Stderr = original
		_ = writer.Close()
		_ = reader.Close()
	}()
	data := make(chan []byte, 1)
	go func() {
		body, _ := io.ReadAll(reader)
		data <- body
	}()
	call()
	_ = writer.Close()
	return <-data
}

func runNativeLogTurn(t *testing.T, g *gateway, op *creativeTurn, recovering bool) []byte {
	t.Helper()
	account, err := g.acquireMedia()
	if err != nil {
		t.Fatal(err)
	}
	return captureNativeFailureLog(t, func() {
		g.runCreative(op, account, mediaInput{Prompt: "sentinel-prompt", N: 1}, nil, recovering)
	})
}

func TestRunCreativeLogsGenerateAndRecoverWithoutChangingUnknownBinding(t *testing.T) {
	g, client, op, sid := nativeLogFixture(t)
	client.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
		if err := muse.TurnOptionsFromContext(ctx).OnAccepted("sentinel-ack"); err != nil {
			t.Fatal(err)
		}
		return nil, &muse.NoRetry{Err: &muse.Error{Kind: muse.KindTransient, Msg: "读取对话记录失败 sentinel-token", Err: context.DeadlineExceeded}}
	}
	data := runNativeLogTurn(t, g, op, false)
	entry := readSafeLog(t, data)
	assertNoCreativeLogSecrets(t, data, sid)
	if entry["phase"] != "generate" || entry["reason"] != "sdk_error" || entry["turn_id"] != op.ID || entry["conversation_id"] != op.Conversation {
		t.Fatal("native dispatcher did not emit an attributable generate failure")
	}
	stored := g.creativeState().turn(op.Owner, op.ID)
	conversation := g.creativeState().conversation(op.Owner, op.Conversation)
	if stored.State != "unknown" || stored.ErrorCode != "upstream_state_unknown" || stored.MessageID != "sentinel-ack" || conversation.Pending != op.ID || conversation.Confirmed != 0 || conversation.Revision != 1 {
		t.Fatal("logging changed unknown, ACK or revision semantics")
	}
	recovery := &recoverableCreativeFake{fakeMediaClient: client, recover: func() ([]muse.Media, error) {
		return nil, &muse.NoRetry{Err: &muse.Error{Kind: muse.KindRateLimit, Msg: "sentinel-token"}}
	}}
	g.client = recovery
	if err := g.creativeState().running(op.Owner, op.ID, true); err != nil {
		t.Fatal(err)
	}
	data = runNativeLogTurn(t, g, stored, true)
	entry = readSafeLog(t, data)
	assertNoCreativeLogSecrets(t, data, sid)
	if entry["phase"] != "recover" || entry["error_kind"] != "rate_limit" || entry["turn_id"] != op.ID || entry["conversation_id"] != op.Conversation {
		t.Fatal("native dispatcher did not retain the recovery cause and original identity")
	}
	stored = g.creativeState().turn(op.Owner, op.ID)
	if stored.State != "unknown" || stored.ErrorCode != "upstream_state_unknown" || stored.MessageID != "sentinel-ack" || client.generateCalls.Load() != 1 || recovery.recoverCalls.Load() != 1 {
		t.Fatal("logging replayed generation or changed recovery semantics")
	}
	matched, err := g.creativeState().existing(op.Owner, "turn-key", "turn-fingerprint")
	if err != nil || matched != op.ID {
		t.Fatal("logging changed the original idempotency binding")
	}
}

func TestRunCreativeLogsUnconfirmedOutputReasons(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		ack          bool
		output       string
	}{
		{"no-media", "media_output_missing", true, ""},
		{"wrong-kind", "output_registration_failed", true, "wrong-kind"},
		{"registration", "output_registration_failed", true, "missing-file"},
		{"missing-ack", "accepted_message_missing", false, "image"},
	} {
		t.Run(test.name, func(t *testing.T) {
			g, client, op, sid := nativeLogFixture(t)
			client.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
				if test.ack {
					if err := muse.TurnOptionsFromContext(ctx).OnAccepted("sentinel-ack"); err != nil {
						t.Fatal(err)
					}
				}
				switch test.output {
				case "wrong-kind":
					return []muse.Media{{Mime: "video/mp4", Filename: "private-output.mp4"}}, nil
				case "missing-file":
					return []muse.Media{{Mime: "image/png", Filename: "private-output.png"}}, nil
				case "image":
					name, data := "private-output.png", imageBytes(t)
					if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), data, 0600); err != nil {
						t.Fatal(err)
					}
					return []muse.Media{{Mime: "image/png", Filename: name, Bytes: int64(len(data))}}, nil
				default:
					return nil, nil
				}
			}
			data := runNativeLogTurn(t, g, op, false)
			entry := readSafeLog(t, data)
			assertNoCreativeLogSecrets(t, data, sid)
			if entry["reason"] != test.reason || entry["terminal_state"] != "unknown" || entry["terminal_code"] != "creative_result_unconfirmed" || entry["outcome_unknown"] != true {
				t.Fatal("unconfirmed native result lost its fixed safe reason")
			}
			stored := g.creativeState().turn(op.Owner, op.ID)
			if stored.State != "unknown" || stored.ErrorCode != "creative_result_unconfirmed" {
				t.Fatal("logging changed an unconfirmed output into a different terminal result")
			}
			if test.reason != "output_registration_failed" {
				if _, exists := entry["cause_code"]; exists {
					t.Fatal("a non-error branch invented an SDK cause")
				}
			}
		})
	}
}

func TestRunCreativeSuccessDoesNotEmitFailure(t *testing.T) {
	g, _, op, _ := nativeLogFixture(t)
	if data := runNativeLogTurn(t, g, op, false); len(data) != 0 {
		t.Fatal("successful native generation emitted a failure log")
	}
	if g.creativeState().turn(op.Owner, op.ID).State != "completed" {
		t.Fatal("logging changed successful generation")
	}
}
