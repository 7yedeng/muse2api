package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

func asyncImageRequest(g *gateway, ctx context.Context, path, key, cid string, revision int64, body []byte, contentType string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://"+listenAddress+path, bytes.NewReader(body)).WithContext(ctx)
	r.RemoteAddr = "127.0.0.1:23456"
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("X-Muse-Owner", creativeOwnerA)
	r.Header.Set("Idempotency-Key", key)
	r.Header.Set("X-Muse-Conversation-Id", cid)
	r.Header.Set("X-Muse-Expected-Revision", strconv.FormatInt(revision, 10))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func blockedImageGenerator(t *testing.T, g *gateway, client *fakeMediaClient) (<-chan struct{}, func()) {
	t.Helper()
	started, permit := make(chan struct{}), make(chan struct{})
	var release sync.Once
	original := client.generate
	client.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
		close(started)
		select {
		case <-permit:
			return original(ctx, request)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	unblock := func() { release.Do(func() { close(permit) }) }
	t.Cleanup(func() {
		unblock()
		deadline := time.Now().Add(3 * time.Second)
		for {
			g.mu.Lock()
			busy := g.busy
			g.mu.Unlock()
			if !busy {
				return
			}
			if time.Now().After(deadline) {
				t.Error("candidate generator did not release its busy slot")
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	return started, unblock
}

func waitCreativeImageState(t *testing.T, g *gateway, turn, state string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		value := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+turn, creativeOwnerA, "", "", 0, nil), 200)
		if value["state"] == state {
			return value
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn did not reach %s", state)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCreativeAsyncImageReturnsBeforeGenerationAndKeepsOriginalTurn(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "async-project", "async-image")
	started, unblock := blockedImageGenerator(t, g, client)
	input := []byte(`{"model":"muse-image","prompt":"synthetic slow image","async":true}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response <- asyncImageRequest(g, ctx, "/v1/images/generations", "async-image", cid, 0, input, "application/json")
	}()
	var accepted map[string]any
	select {
	case value := <-response:
		accepted = creativeJSON(t, value, 202)
	case <-time.After(time.Second):
		unblock()
		t.Fatal("async admission waited for the upstream image")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("admitted image was not dispatched")
	}
	turn := accepted["id"].(string)
	meta := accepted["muse"].(map[string]any)
	if accepted["object"] != "muse.turn" || accepted["kind"] != "image" || accepted["async"] != true || meta["async"] != true || meta["turn_id"] != turn || meta["conversation_id"] != cid || accepted["state"] != "running" {
		t.Fatal("async acknowledgement lost its original binding")
	}
	if accepted["result"] != nil || accepted["data"] != nil {
		t.Fatal("admission claimed a completed image")
	}
	if client.generateCalls.Load() != 1 {
		t.Fatal("initial async admission did not dispatch exactly once")
	}
	status := creativeJSON(t, request(g, "GET", "/setup/status", "", false), 200)
	if status["request_in_flight"] != true {
		t.Fatal("private status did not report the shared busy slot")
	}
	replay := creativeJSON(t, asyncImageRequest(g, context.Background(), "/v1/images/generations", "async-image", cid, 0, input, "application/json"), 202)
	if replay["id"] != turn || client.generateCalls.Load() != 1 {
		t.Fatal("same pending operation dispatched another image")
	}
	// Delivery mode participates only for true, so changing it is a conflict.
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "async-image", cid, 0, map[string]any{"model": "muse-image", "prompt": "synthetic slow image"}), 409)
	creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+turn, creativeOwnerB, "", "", 0, nil), 404)
	waitCreativeImageState(t, g, turn, "running")
	// A client disappearing after the ACK must not cancel/re-dispatch the turn.
	cancel()
	unblock()
	completed := waitCreativeImageState(t, g, turn, "completed")
	deadline := time.Now().Add(time.Second)
	for {
		status = creativeJSON(t, request(g, "GET", "/setup/status", "", false), 200)
		if status["request_in_flight"] == false {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("private status retained a completed shared busy slot")
		}
		time.Sleep(time.Millisecond)
	}
	file := creativeFirstFile(t, completed["result"].(map[string]any))
	if completed["async"] != true || completed["muse"].(map[string]any)["async"] != true {
		t.Fatal("completed result lost persisted async delivery mode")
	}
	finishedReplay := creativeJSON(t, asyncImageRequest(g, context.Background(), "/v1/images/generations", "async-image", cid, 0, input, "application/json"), 200)
	if creativeFirstFile(t, finishedReplay) != file || client.generateCalls.Load() != 1 {
		t.Fatal("completed operation did not reuse the original image")
	}
	lookup := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/conversations/"+cid+"/operation", creativeOwnerA, "async-image", "", 0, nil), 200)
	if lookup["id"] != turn {
		t.Fatal("original operation lookup changed identity")
	}
}

func TestCreativeAsyncMultipartEditUsesReferenceAndOriginalTurn(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "multipart-project", "multipart-async")
	started, unblock := blockedImageGenerator(t, g, client)
	var payload bytes.Buffer
	writer := multipart.NewWriter(&payload)
	for _, field := range [][2]string{{"model", "muse-image"}, {"prompt", "synthetic edit"}, {"async", "true"}} {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			t.Fatal(err)
		}
	}
	part, err := writer.CreateFormFile("image", "reference.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(imageBytes(t)); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	accepted := creativeJSON(t, asyncImageRequest(g, context.Background(), "/v1/images/edits", "multipart-edit", cid, 0, payload.Bytes(), writer.FormDataContentType()), 202)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("async edit was not dispatched")
	}
	client.mu.Lock()
	refs := append([]muse.RefImage(nil), client.refs...)
	client.mu.Unlock()
	if len(refs) != 1 || !bytes.Equal(refs[0].Data, imageBytes(t)) {
		t.Fatal("multipart reference bytes changed")
	}
	unblock()
	waitCreativeImageState(t, g, accepted["id"].(string), "completed")
	if client.generateCalls.Load() != 1 {
		t.Fatal("multipart admission dispatched more than once")
	}
}

func TestCreativeAsyncImageUnknownRemainsFencedAndPersisted(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "unknown-project", "async-unknown")
	client.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
		if err := muse.TurnOptionsFromContext(ctx).OnAccepted("original-async-ack"); err != nil {
			return nil, &muse.NoRetry{Err: err}
		}
		return nil, &muse.NoRetry{Err: errors.New("synthetic lost completion")}
	}
	input := []byte(`{"model":"muse-image","prompt":"synthetic unknown","async":true}`)
	accepted := creativeJSON(t, asyncImageRequest(g, context.Background(), "/v1/images/generations", "unknown-image", cid, 0, input, "application/json"), 202)
	turn := accepted["id"].(string)
	waitCreativeImageState(t, g, turn, "unknown")
	creativeJSON(t, asyncImageRequest(g, context.Background(), "/v1/images/generations", "unknown-image", cid, 0, input, "application/json"), 409)
	creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "must-not-append", cid, 1, map[string]any{"model": "muse-image", "prompt": "next", "async": true}), 409)
	if client.generateCalls.Load() != 1 {
		t.Fatal("unknown async operation was replayed")
	}
	op := g.creativeState().turn(ownerHashForTest(creativeOwnerA), turn)
	if !op.Async || op.MessageID != "original-async-ack" || op.State != "unknown" {
		t.Fatal("async state lost the original execution identity")
	}
}

func TestCreativeOmittedAndFalseAsyncKeepSynchronousResponse(t *testing.T) {
	for _, suffix := range []string{"", `,"async":false`} {
		t.Run(suffix, func(t *testing.T) {
			g, client, _ := newCreativeFixture(t)
			cid := createCreativeProject(t, g, creativeOwnerA, "sync-project", "sync-image")
			started, unblock := blockedImageGenerator(t, g, client)
			input := []byte(`{"model":"muse-image","prompt":"still synchronous"` + suffix + `}`)
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				response <- asyncImageRequest(g, context.Background(), "/v1/images/generations", "sync-image", cid, 0, input, "application/json")
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("synchronous fixture did not start")
			}
			select {
			case <-response:
				t.Fatal("old synchronous request returned before completion")
			case <-time.After(30 * time.Millisecond):
			}
			unblock()
			select {
			case value := <-response:
				result := creativeJSON(t, value, 200)
				creativeFirstFile(t, result)
				if _, present := result["muse"].(map[string]any)["async"]; present {
					t.Fatal("old synchronous result acquired new metadata")
				}
			case <-time.After(time.Second):
				t.Fatal("synchronous result did not complete")
			}
		})
	}
}

func TestAsyncMediaJSONAndMultipartStrictness(t *testing.T) {
	for _, value := range []string{"true", "false", "null", `"true"`, "0", "[]", "{}", `true,"async":true`, `false,"async":true`} {
		t.Run("json-"+value, func(t *testing.T) {
			input := `{"model":"muse-image","prompt":"synthetic","async":` + value + `}`
			r := httptest.NewRequest("POST", "http://localhost/v1/images/generations", strings.NewReader(input))
			r.Header.Set("Content-Type", "application/json")
			parsed, err := parseMediaInput(httptest.NewRecorder(), r, "image")
			valid := value == "true" || value == "false"
			if (err == nil) != valid || valid && parsed.Async != (value == "true") {
				t.Fatal("async JSON did not enforce exactly one boolean")
			}
		})
	}
	for _, fields := range [][]string{{"true"}, {"false"}, {"null"}, {"TRUE"}, {" true"}, {"1"}, {"false", "true"}, {"true", "true"}} {
		t.Run("multipart-"+strings.Join(fields, ","), func(t *testing.T) {
			var payload bytes.Buffer
			writer := multipart.NewWriter(&payload)
			if writer.WriteField("prompt", "synthetic") != nil {
				t.Fatal("multipart fixture")
			}
			for _, field := range fields {
				if writer.WriteField("async", field) != nil {
					t.Fatal("multipart fixture")
				}
			}
			if writer.Close() != nil {
				t.Fatal("multipart fixture")
			}
			r := httptest.NewRequest("POST", "http://localhost/v1/images/generations", bytes.NewReader(payload.Bytes()))
			r.Header.Set("Content-Type", writer.FormDataContentType())
			parsed, err := parseMediaInput(httptest.NewRecorder(), r, "image")
			valid := len(fields) == 1 && (fields[0] == "true" || fields[0] == "false")
			if (err == nil) != valid || valid && parsed.Async != (fields[0] == "true") {
				t.Fatal("async multipart did not enforce one explicit boolean")
			}
		})
	}
}

func TestAsyncFlagRequiresNativeImageAndNeverChangesVideo(t *testing.T) {
	g, client := mediaFixture(t)
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		result := mediaRequest(g, "POST", path, []byte(`{"model":"muse-image","prompt":"synthetic","async":true}`), "application/json", creativeOwnerA, "unsupported-async")
		creativeJSON(t, result, 400)
	}
	for _, flag := range []string{"true", "false"} {
		result := mediaRequest(g, "POST", "/v1/videos", []byte(`{"model":"muse-video","prompt":"synthetic","async":`+flag+`}`), "application/json", creativeOwnerA, "video-explicit-async")
		creativeJSON(t, result, 400)
		var payload bytes.Buffer
		writer := multipart.NewWriter(&payload)
		if writer.WriteField("prompt", "synthetic") != nil || writer.WriteField("async", flag) != nil || writer.Close() != nil {
			t.Fatal("multipart video fixture")
		}
		result = mediaRequest(g, "POST", "/v1/videos", payload.Bytes(), writer.FormDataContentType(), creativeOwnerA, "video-multipart-async")
		creativeJSON(t, result, 400)
	}
	if client.generateCalls.Load() != 0 {
		t.Fatal("unsupported async operation reached the SDK")
	}
}

func TestCreativeAsyncCapabilityDoesNotPublishPrivateBusyState(t *testing.T) {
	g, _, _ := newCreativeFixture(t)
	capabilities := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/capabilities", creativeOwnerA, "", "", 0, nil), 200)
	if capabilities["async_images"] != true {
		t.Fatal("native async image capability was not advertised")
	}
	if _, present := capabilities["request_in_flight"]; present {
		t.Fatal("private busy state escaped through public capabilities")
	}
}

func TestAsyncFingerprintKeepsPublishedFalseFixtures(t *testing.T) {
	cases := []struct {
		input mediaInput
		want  string
	}{
		{mediaInput{Model: "muse-image", Prompt: "legacy fixture", ResponseFormat: "url", N: 1}, "fd97805d8da8ef29c8737237aae78dd11dd7e0c5cd34d1f2cc225f47c0f8bdf3"},
		{mediaInput{Model: "muse-image", Prompt: "legacy reference", ResponseFormat: "b64_json", N: 2, Refs: []referenceSource{{Value: "file-" + strings.Repeat("a", 48), Data: []byte("reference-bytes"), Mime: "image/png"}}}, "34aeaf3762c7d9a704cd5fce7980ea9ece60d9a97e636e25e5bff4b66d9de5d2"},
	}
	for _, test := range cases {
		if got := mediaFingerprint(test.input); got != test.want {
			t.Fatal("published synchronous fingerprint changed")
		}
		test.input.Async = false
		if got := mediaFingerprint(test.input); got != test.want {
			t.Fatal("explicit false changed a published fingerprint")
		}
		test.input.Async = true
		if got := mediaFingerprint(test.input); got == test.want {
			t.Fatal("async true did not bind the delivery mode")
		}
	}
}

func TestAsyncTurnDeliverySurvivesRestartAndOldStateOmitsFlag(t *testing.T) {
	root := t.TempDir()
	store, err := openCreativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	conversation, err := store.create("owner", "binding", "client", "chat", "", "create", "create-fingerprint")
	if err != nil {
		t.Fatal(err)
	}
	op, err := store.reserveWithAsync("owner", conversation.ID, "binding", "async-op", "async-fingerprint", "/v1/images/generations", "image", 0, nil, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.running("owner", op.ID, false); err != nil {
		t.Fatal(err)
	}
	if err = store.accepted("owner", op.ID, "original-ack"); err != nil {
		t.Fatal(err)
	}
	store.close()
	store, err = openCreativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	restored := store.turn("owner", op.ID)
	if !restored.Async || restored.State != "unknown" || restored.MessageID != "original-ack" || store.conversation("owner", conversation.ID).Pending != op.ID {
		t.Fatal("restart changed original async identity or pending fence")
	}
	old, err := json.Marshal(creativeTurn{Kind: "image"})
	if err != nil || bytes.Contains(old, []byte(`"async"`)) {
		t.Fatal("old false/absent snapshots gained a field")
	}
	invalid := *restored
	invalid.Kind, invalid.Endpoint, invalid.TaskID = "video", "/v1/videos", "video-"+strings.Repeat("a", 48)
	state := store.state
	state.Turns = map[string]*creativeTurn{invalid.ID: &invalid}
	if validateCreativeState(state) == nil {
		t.Fatal("async delivery admitted an unsupported video state")
	}
}
