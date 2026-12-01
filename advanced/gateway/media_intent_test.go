package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

const intentPrompt = "  白瓷杯场景；固定镜头；时长约4秒；1920×1080；保留环境音。\n"

func assertMediaIntent(t *testing.T, prompt, original, kind string, count, refs int) {
	t.Helper()
	if !strings.HasPrefix(prompt, original+"\n\n") || strings.Count(prompt, "[API media output requirement]") != 1 {
		t.Fatal("media intent lost the original prompt or duplicated the instruction")
	}
	if !strings.Contains(prompt, "required output media type is "+kind) || !strings.Contains(prompt, "actual generated "+kind+" file") {
		t.Fatal("media intent did not require the endpoint's actual output files")
	}
	if kind == "image" {
		if !strings.Contains(prompt, "Each output image must be a single still image.") {
			t.Fatal("image intent did not explicitly require static images")
		}
		if !strings.Contains(prompt, fmt.Sprintf("exactly %d ", count)) {
			t.Fatal("image intent lost its requested output count")
		}
		if refs > 0 && !strings.Contains(prompt, "Edit or transform the supplied reference image(s)") {
			t.Fatal("image references did not select an edit/transform instruction")
		}
		if refs == 0 && !strings.Contains(prompt, "Generate exactly") {
			t.Fatal("text-only image request did not select generation")
		}
	} else if !strings.Contains(prompt, "exactly one video") {
		t.Fatal("video intent did not require one video")
	}
	if refs > 0 && !strings.Contains(prompt, "supplied reference image(s)") {
		t.Fatal("media intent lost reference guidance")
	}
}

func TestMediaIntentPromptPreservesCreativeRequirements(t *testing.T) {
	for _, test := range []struct {
		kind        string
		count, refs int
	}{
		{"image", 1, 0}, {"image", 3, 0}, {"image", 1, 1}, {"image", 4, 3},
		{"video", 1, 0}, {"video", 1, 2},
	} {
		t.Run(fmt.Sprintf("%s-n%d-ref%d", test.kind, test.count, test.refs), func(t *testing.T) {
			assertMediaIntent(t, mediaIntentPrompt(intentPrompt, test.kind, test.count, test.refs), intentPrompt, test.kind, test.count, test.refs)
		})
	}
	if got := mediaIntentPrompt(intentPrompt, "chat", 1, 0); got != intentPrompt {
		t.Fatal("unknown/non-media kind received a media instruction")
	}
}

func waitIntentDispatcher(t *testing.T, g *gateway) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		g.mu.Lock()
		busy := g.busy
		g.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("local fake media dispatcher did not finish")
}

// Requests are delivered directly to ServeHTTP with recorder objects. No HTTP
// listener, network request, login or real model is involved in these tests.
func TestMediaIntentUsedByNativeAndLegacyDispatches(t *testing.T) {
	for _, test := range []struct {
		name, kind, path string
		native, ref      bool
		count            int
	}{
		{"native-image-one", "image", "/v1/images/generations", true, false, 1},
		{"native-image-many", "image", "/v1/images/generations", true, false, 3},
		{"native-edit", "image", "/v1/images/edits", true, true, 1},
		{"native-video", "video", "/v1/videos", true, false, 1},
		{"native-reference-video", "video", "/v1/videos", true, true, 1},
		{"legacy-image-one", "image", "/v1/images/generations", false, false, 1},
		{"legacy-image-many", "image", "/v1/images/generations", false, false, 3},
		{"legacy-edit", "image", "/v1/images/edits", false, true, 1},
		{"legacy-video", "video", "/v1/videos", false, false, 1},
		{"legacy-reference-video", "video", "/v1/videos", false, true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var g *gateway
			var client *fakeMediaClient
			cid := ""
			if test.native {
				g, client, _ = newCreativeFixture(t)
				cid = createCreativeProject(t, g, creativeOwnerA, "project", test.name)
			} else {
				g, client = mediaFixture(t)
			}
			original := client.generate
			captured := make(chan muse.GenRequest, 1)
			client.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
				captured <- request
				return original(ctx, request)
			}
			body := map[string]any{"model": "muse-" + test.kind, "prompt": intentPrompt}
			if test.kind == "image" {
				body["n"] = test.count
			}
			reference := imageBytes(t)
			refCount := 0
			if test.ref {
				refCount = 1
				body["input_reference"] = "data:image/png;base64," + base64.StdEncoding.EncodeToString(reference)
			}
			encoded, _ := json.Marshal(body)
			probe := httptest.NewRequest("POST", "http://localhost"+test.path, bytes.NewReader(encoded))
			probe.Header.Set("Content-Type", "application/json")
			input, err := parseMediaInput(httptest.NewRecorder(), probe, test.kind)
			if err != nil {
				t.Fatal(err)
			}
			fingerprint := mediaFingerprint(input)
			var response *httptest.ResponseRecorder
			if test.native {
				response = creativeRequest(g, "POST", test.path, creativeOwnerA, "dispatch", cid, 0, body)
			} else {
				response = mediaRequest(g, "POST", test.path, encoded, "application/json", creativeOwnerA, "dispatch")
			}
			wantStatus := 200
			if test.kind == "video" {
				wantStatus = 202
			}
			if response.Code != wantStatus {
				t.Fatalf("local dispatch status=%d want=%d", response.Code, wantStatus)
			}
			var request muse.GenRequest
			select {
			case request = <-captured:
			case <-time.After(3 * time.Second):
				t.Fatal("local dispatch did not call the fake SDK")
			}
			waitIntentDispatcher(t, g)
			assertMediaIntent(t, request.Prompt, intentPrompt, test.kind, test.count, refCount)
			if request.Kind != test.kind || request.N != test.count || len(request.Refs) != refCount || client.generateCalls.Load() != 1 {
				t.Fatal("media instruction changed SDK kind, count, references or submission count")
			}
			if refCount > 0 && (!bytes.Equal(request.Refs[0].Data, reference) || request.Refs[0].Mime != "image/png") {
				t.Fatal("media instruction changed the supplied reference bytes or MIME")
			}
			if input.Prompt != intentPrompt || fingerprint != mediaFingerprint(input) {
				t.Fatal("wire media instruction mutated the caller input")
			}
			if test.native {
				op := g.creativeState().operationByKey(ownerHashForTest(creativeOwnerA), cid, "dispatch")
				want := creativeDigest(struct {
					CID, Endpoint, Input string
					Revision             int64
				}{cid, test.path, fingerprint, 0})
				if op == nil || op.Fingerprint != want || op.State != "completed" {
					t.Fatal("native media intent changed original request fingerprint or completion")
				}
			} else if test.kind == "video" {
				id := responseMap(t, response)["id"].(string)
				g.media.mu.Lock()
				job := *g.media.jobs[id]
				g.media.mu.Unlock()
				if job.Fingerprint != fingerprint || job.State != "completed" {
					t.Fatal("legacy video media intent changed original request fingerprint or completion")
				}
			}
		})
	}
}

func TestMediaIntentDoesNotChangeChat(t *testing.T) {
	g, client := mediaFixture(t)
	body, _ := json.Marshal(map[string]any{"model": "muse-default", "messages": []any{map[string]any{"role": "user", "content": intentPrompt}}})
	response := mediaRequest(g, "POST", "/v1/chat/completions", body, "application/json", creativeOwnerA, "")
	if response.Code != 200 {
		t.Fatal("chat fixture failed")
	}
	client.mu.Lock()
	prompt := client.prompt
	client.mu.Unlock()
	if !strings.Contains(prompt, strings.TrimSpace(intentPrompt)) || strings.Contains(prompt, "[API media output requirement]") || client.generateCalls.Load() != 0 {
		t.Fatal("chat was changed into a media request")
	}
}

func TestMediaIntentKeepsOldUnknownLookupAndRecovery(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "project", "old-project")
	owner := ownerHashForTest(creativeOwnerA)
	input := mediaInput{Model: "muse-image", Prompt: intentPrompt, N: 1, ResponseFormat: "url"}
	fingerprint := creativeDigest(struct {
		CID, Endpoint, Input string
		Revision             int64
	}{cid, "/v1/images/generations", mediaFingerprint(input), 0})
	op, err := g.creativeState().reserve(owner, cid, g.creativeBindingFor(g.account), "old-operation", fingerprint, "/v1/images/generations", "image", 0, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = g.creativeState().running(owner, op.ID, false); err != nil {
		t.Fatal(err)
	}
	if err = g.creativeState().accepted(owner, op.ID, "original-ack"); err != nil {
		t.Fatal(err)
	}
	if err = g.creativeState().finish(owner, op.ID, "unknown", "upstream_state_unknown", nil); err != nil {
		t.Fatal(err)
	}
	client.generate = func(context.Context, muse.GenRequest) ([]muse.Media, error) {
		t.Fatal("old unknown was dispatched as a new generation")
		return nil, errors.New("unexpected generation")
	}
	body := map[string]any{"model": "muse-image", "prompt": intentPrompt, "n": 1}
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "old-operation", cid, 0, body), 409)
	creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+op.ID, creativeOwnerA, "", "", 0, nil), 200)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "different-operation", cid, 1, body), 409)
	recovery := &recoverableCreativeFake{fakeMediaClient: client, recover: func() ([]muse.Media, error) {
		return nil, &muse.NoRetry{Err: errors.New("original media not yet confirmed")}
	}}
	g.client = recovery
	if err = g.creativeState().running(owner, op.ID, true); err != nil {
		t.Fatal(err)
	}
	_ = runNativeLogTurn(t, g, g.creativeState().turn(owner, op.ID), true)
	stored := g.creativeState().turn(owner, op.ID)
	if client.generateCalls.Load() != 0 || recovery.recoverCalls.Load() != 1 || stored.ID != op.ID || stored.Fingerprint != fingerprint || stored.MessageID != "original-ack" || stored.State != "unknown" {
		t.Fatal("media intent changed old unknown, original identity or recovery semantics")
	}
}
