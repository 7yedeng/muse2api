package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

func TestImageMissingSessionHasAuthenticationMessageWithoutGeneration(t *testing.T) {
	g, client := mediaFixture(t)
	g.account = nil
	g.state = "authentication_required"
	response := mediaRequest(g, http.MethodPost, "/v1/images/generations",
		[]byte(`{"model":"muse-image","prompt":"A small paper boat."}`), "application/json", "owner-a", "auth-check")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Should-Retry") != "false" {
		t.Fatal("missing-session response did not prohibit automatic replay")
	}
	errValue := responseMap(t, response)["error"].(map[string]any)
	message, _ := errValue["message"].(string)
	if errValue["code"] != "upstream_auth_required" || !strings.Contains(message, "upstream session requires reauthentication") ||
		!strings.Contains(message, "operator to restore the Muse login") || !strings.Contains(message, "Do not automatically replay") ||
		strings.Contains(message, "unsupported or invalid") {
		t.Fatalf("authentication error was not distinguished from invalid input: %v", errValue)
	}
	if client.generateCalls.Load() != 0 || g.busy || g.account != nil {
		t.Fatal("missing session changed admission state or called the generator")
	}
}

func TestImageBusyHasAdmissionMessageWithoutGeneration(t *testing.T) {
	g, client := mediaFixture(t)
	g.busy = true
	account := g.account
	response := mediaRequest(g, http.MethodPost, "/v1/images/generations",
		[]byte(`{"model":"muse-image","prompt":"A small paper boat."}`), "application/json", "owner-a", "busy-check")
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	errValue := responseMap(t, response)["error"].(map[string]any)
	if errValue["code"] != "gateway_busy" || errValue["message"] != "One request is already in progress; no upstream request was submitted." {
		t.Fatalf("busy error was not distinguished from invalid input: %v", errValue)
	}
	if client.generateCalls.Load() != 0 || !g.busy || g.account != account {
		t.Fatal("busy response changed the active operation or called the generator")
	}
}

func TestImageInvalidInputRetainsOriginalErrorMessage(t *testing.T) {
	g, client := mediaFixture(t)
	response := mediaRequest(g, http.MethodPost, "/v1/images/generations",
		[]byte(`{"model":"muse-image","prompt":" "}`), "application/json", "owner-a", "input-check")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	errValue := responseMap(t, response)["error"].(map[string]any)
	if errValue["code"] != "invalid_media_prompt" || errValue["message"] != "The media request or image reference is unsupported or invalid." {
		t.Fatalf("ordinary input contract changed: %v", errValue)
	}
	if client.generateCalls.Load() != 0 || g.busy {
		t.Fatal("invalid input reached generation")
	}
}

func TestVideoAuthenticationFailureExplainsLoginAndKeepsOriginalTask(t *testing.T) {
	g, client := mediaFixture(t)
	client.generate = func(context.Context, muse.GenRequest) ([]muse.Media, error) {
		return nil, &muse.Error{Kind: muse.KindAuth, Msg: "synthetic session rejection"}
	}
	created := mediaRequest(g, http.MethodPost, "/v1/videos",
		[]byte(`{"model":"muse-video","prompt":"A small paper boat moves gently."}`), "application/json", "owner-a", "original-video-auth")
	if created.Code != http.StatusAccepted {
		t.Fatalf("create status=%d body=%s", created.Code, created.Body.String())
	}
	initial := responseMap(t, created)
	id := initial["id"].(string)
	if initial["state"] != "queued" {
		t.Fatal("creation acknowledgement contract changed")
	}
	waitVideo(t, g, id, "failed")
	for i := 0; i < 2; i++ {
		response := mediaRequest(g, http.MethodGet, "/v1/videos/"+id, nil, "", "owner-a", "")
		if response.Code != http.StatusOK {
			t.Fatalf("query status=%d", response.Code)
		}
		value := responseMap(t, response)
		errValue := value["error"].(map[string]any)
		message, _ := errValue["message"].(string)
		if value["id"] != id || value["state"] != "failed" || value["status"] != "failed" ||
			value["progress"] != float64(1) || value["created_at"] != initial["created_at"] ||
			errValue["code"] != "upstream_auth_required" || !strings.Contains(message, "upstream session requires reauthentication") ||
			!strings.Contains(message, "restore the Muse login") || !strings.Contains(message, "Do not automatically replay") {
			t.Fatalf("unexpected authentication task response: %v", value)
		}
	}
	if client.generateCalls.Load() != 1 {
		t.Fatal("status queries replayed generation")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.account != nil || g.state != "authentication_required" {
		t.Fatal("authentication classification changed")
	}
}

func TestVideoOtherErrorMessagesAndStoredFieldsRemainUnchanged(t *testing.T) {
	for _, code := range []string{"upstream_refusal", "upstream_state_unknown", "upstream_quota_exhausted", "media_output_unavailable"} {
		t.Run(code, func(t *testing.T) {
			job := videoJob{ID: "video-original", Owner: "synthetic-owner", Model: "muse-video", State: "failed", Progress: 1,
				CreatedAt: 123, CompletedAt: 456, ErrorCode: code, Fingerprint: "synthetic-fingerprint", Idempotency: "synthetic-idempotency"}
			before, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			value := videoObject(job)
			errValue := value["error"].(map[string]string)
			if errValue["code"] != code || errValue["message"] != "The task did not complete with an available video. Do not automatically replay an unknown task." {
				t.Fatalf("non-auth error contract changed: %v", errValue)
			}
			after, err := json.Marshal(job)
			if err != nil || string(before) != string(after) {
				t.Fatal("error rendering mutated stored task fields")
			}
		})
	}
}
