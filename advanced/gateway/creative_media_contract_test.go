package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

func TestAdapterProgressStageIsNotRenderPercent(t *testing.T) {
	if adapterProgressStage(35) != "text_without_requested_media" || adapterProgressStage(100) != "stored" || adapterProgressStage(7) != "adapter_stage" {
		t.Fatal("adapter progress stages changed")
	}
	status, code, message := classifyError(&muse.MediaTypeMismatch{Requested: "image", Observed: []muse.Media{{Filename: "secret-clip.mp4", Mime: "video/mp4"}}})
	if status != 409 || code != "media_type_mismatch" || bytes.Contains([]byte(message), []byte("secret-clip")) {
		t.Fatalf("mismatch classification leaked or collapsed: %d %s %s", status, code, message)
	}
}

func writeNamedMedia(t *testing.T, g *gateway, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(g.media.mediaDir, name), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCreativeImageEditMismatchRegistersVideoAndReleasesFence(t *testing.T) {
	g, client, seen := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "contract-project", "contract-image")
	first := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "contract-image", cid, 0, map[string]any{"model": "muse-image", "prompt": "original still"}), 200)
	fileID := creativeFirstFile(t, first)
	original := client.generate
	const artifact = "unexpected-contract.mp4"
	client.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
		if request.OnProgress != nil {
			request.OnProgress(35)
		}
		opts := muse.TurnOptionsFromContext(ctx)
		if err := opts.OnAccepted("ack-mismatch"); err != nil {
			t.Fatal(err)
		}
		if request.Kind != "image" || len(request.Refs) != 1 || !bytes.Contains([]byte(request.Prompt), []byte("keep the cup")) {
			t.Fatal("mismatch dispatch changed the image edit contract")
		}
		data := videoBytes()
		writeNamedMedia(t, g, artifact, data)
		return nil, &muse.MediaTypeMismatch{Requested: "image", Observed: []muse.Media{{Filename: artifact, Mime: "video/mp4", Kind: "video", Bytes: int64(len(data)), Seconds: 4}}}
	}
	body := map[string]any{"model": "muse-image", "prompt": "keep the cup", "input_reference": []any{map[string]any{"file_id": fileID}}}
	failed := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/edits", creativeOwnerA, "contract-edit", cid, 1, body), 503)
	if failed["error"].(map[string]any)["code"] != "media_type_mismatch" || failed["output_contract"] != "mismatched" {
		t.Fatalf("sync edit did not report a typed mismatch: %v", failed)
	}
	observed := failed["observed_media"].([]any)[0].(map[string]any)
	alternate := observed["file_id"].(string)
	if observed["kind"] != "video" || observed["mime"] != "video/mp4" || observed["url"] != "/v1/files/"+alternate+"/content" {
		t.Fatalf("alternate video was not retrievable: %v", observed)
	}
	turnID := failed["muse"].(map[string]any)["turn_id"].(string)
	queried := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+turnID, creativeOwnerA, "", "", 0, nil), 200)
	if queried["state"] != "failed" || queried["output_contract"] != "mismatched" || queried["progress"] != float64(35) || queried["progress_stage"] != "text_without_requested_media" || queried["result"] != nil {
		t.Fatalf("query could not distinguish a finished type mismatch from a running or successful image: %v", queried)
	}
	if queried["error"].(map[string]any)["code"] != "media_type_mismatch" {
		t.Fatal("query lost the mismatch code")
	}
	content := creativeRequest(g, "GET", "/v1/files/"+alternate+"/content", creativeOwnerA, "", "", 0, nil)
	if content.Code != 200 || content.Header().Get("Content-Type") != "video/mp4" || !bytes.Equal(content.Body.Bytes(), videoBytes()) {
		t.Fatalf("mismatched video was not delivered: %d %s", content.Code, content.Header().Get("Content-Type"))
	}
	conversation := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/conversations/"+cid, creativeOwnerA, "", "", 0, nil), 200)
	if conversation["state"] != "ready" || conversation["pending_turn_id"] != "" || conversation["revision"] != conversation["confirmed_revision"] {
		t.Fatalf("confirmed mismatch left the project blocked: %v", conversation)
	}
	stored := g.creativeState().operationByKey(ownerHashForTest(creativeOwnerA), cid, "contract-edit")
	if stored.ID != turnID || stored.MessageID != "ack-mismatch" || stored.Endpoint != "/v1/images/edits" || len(stored.References) != 1 || stored.References[0].FileID != fileID || stored.Fingerprint == "" {
		t.Fatal("mismatch rewrote the original edit identity or reference")
	}
	replay := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/edits", creativeOwnerA, "contract-edit", cid, 1, body), 503)
	if replay["muse"].(map[string]any)["turn_id"] != turnID || client.generateCalls.Load() != 2 {
		t.Fatal("replaying the original edit dispatched another generation")
	}
	client.generate = original
	next := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "contract-next", cid, 2, map[string]any{"model": "muse-image", "prompt": "next still"}), 200)
	if creativeFirstFile(t, next) == "" || seen.previous[len(seen.previous)-1] != "ack-mismatch" {
		t.Fatal("a settled mismatch did not leave a continuable project")
	}
}

func TestCreativeRunningProgress35IsNotAFinishedMismatch(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "progress-project", "progress-image")
	started, release := make(chan struct{}), make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			released = true
			close(release)
		}
	})
	client.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
		if err := muse.TurnOptionsFromContext(ctx).OnAccepted("ack-running"); err != nil {
			return nil, err
		}
		if request.OnProgress != nil {
			request.OnProgress(35)
		}
		close(started)
		<-release
		data := videoBytes()
		writeNamedMedia(t, g, "later.mp4", data)
		return nil, &muse.MediaTypeMismatch{Requested: request.Kind, Observed: []muse.Media{{Filename: "later.mp4", Mime: "video/mp4", Kind: "video", Bytes: int64(len(data))}}}
	}
	accepted := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "progress-op", cid, 0, map[string]any{"model": "muse-image", "prompt": "still", "async": true}), 202)
	<-started
	running := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+accepted["id"].(string), creativeOwnerA, "", "", 0, nil), 200)
	if running["state"] != "running" || running["output_contract"] != "pending" || running["progress_stage"] != "text_without_requested_media" || running["observed_media"] != nil {
		t.Fatalf("text-only adapter progress was presented as a finished mismatch: %v", running)
	}
	released = true
	close(release)
	finished := waitCreativeImageState(t, g, accepted["id"].(string), "failed")
	if finished["output_contract"] != "mismatched" || finished["progress_stage"] != "text_without_requested_media" {
		t.Fatalf("settled mismatch lost its stage label: %v", finished)
	}
}

func TestStoredUnknownTurnIsNotRewrittenOnReload(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "unknown-project", "unknown-image")
	client.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
		if err := muse.TurnOptionsFromContext(ctx).OnAccepted("ack-unknown"); err != nil {
			t.Fatal(err)
		}
		return nil, &muse.NoRetry{Err: errors.New("delivery not visible")}
	}
	failed := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "unknown-op", cid, 0, map[string]any{"model": "muse-image", "prompt": "still"}), 409)
	turnID := failed["muse"].(map[string]any)["turn_id"].(string)
	before := g.creativeState().turn(ownerHashForTest(creativeOwnerA), turnID)
	fingerprint := before.Fingerprint
	g.creativeState().close()
	g.creativeMu.Lock()
	g.creativeValue = nil
	g.creativeMu.Unlock()
	if err := g.initCreative(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.creativeState().close)
	queried := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+turnID, creativeOwnerA, "", "", 0, nil), 200)
	if queried["state"] != "unknown" || queried["output_contract"] != "unconfirmed" || queried["observed_media"] != nil || queried["error"].(map[string]any)["code"] != "upstream_state_unknown" {
		t.Fatalf("reload rewrote a historical unknown turn: %v", queried)
	}
	restored := g.creativeState().turn(ownerHashForTest(creativeOwnerA), turnID)
	if restored.Fingerprint != fingerprint || restored.MessageID != "ack-unknown" || restored.State != "unknown" {
		t.Fatal("reload changed the unknown identity")
	}
	conversation := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/conversations/"+cid, creativeOwnerA, "", "", 0, nil), 200)
	if conversation["state"] != "blocked" || conversation["pending_turn_id"] != turnID {
		t.Fatal("reload released an unconfirmed turn")
	}
}

func TestExplicitRecoverCanSettleOriginalMismatchedVideo(t *testing.T) {
	g, client, _ := newCreativeFixture(t)
	cid := createCreativeProject(t, g, creativeOwnerA, "recover-project", "recover-image")
	client.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
		if err := muse.TurnOptionsFromContext(ctx).OnAccepted("ack-recover"); err != nil {
			t.Fatal(err)
		}
		return nil, &muse.NoRetry{Err: errors.New("filtered before this change")}
	}
	failed := creativeJSON(t, creativeRequest(g, "POST", "/v1/images/generations", creativeOwnerA, "recover-op", cid, 0, map[string]any{"model": "muse-image", "prompt": "still"}), 409)
	turnID := failed["muse"].(map[string]any)["turn_id"].(string)
	data := videoBytes()
	writeNamedMedia(t, g, "recovered.mp4", data)
	recovery := &recoverableCreativeFake{fakeMediaClient: client, recover: func() ([]muse.Media, error) {
		return nil, &muse.MediaTypeMismatch{Requested: "image", Observed: []muse.Media{{Filename: "recovered.mp4", Mime: "video/mp4", Kind: "video", Bytes: int64(len(data))}}}
	}}
	g.client = recovery
	creativeJSON(t, creativeRequest(g, "POST", "/v1/muse/turns/"+turnID+"/recover", creativeOwnerA, "", "", 0, map[string]any{}), 202)
	settled := waitCreativeImageState(t, g, turnID, "failed")
	if settled["output_contract"] != "mismatched" || recovery.recoverCalls.Load() != 1 || client.generateCalls.Load() != 1 {
		t.Fatalf("explicit recover generated a new turn or hid the video: %v calls=%d recoveries=%d", settled, client.generateCalls.Load(), recovery.recoverCalls.Load())
	}
	conversation := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/conversations/"+cid, creativeOwnerA, "", "", 0, nil), 200)
	if conversation["pending_turn_id"] != "" || conversation["state"] != "ready" {
		t.Fatal("explicit mismatch recovery left the original fence")
	}
}

func TestLegacyImageAndVideoExposeTypedMismatch(t *testing.T) {
	g, client := mediaFixture(t)
	client.generate = func(_ context.Context, request muse.GenRequest) ([]muse.Media, error) {
		if request.Kind == "image" {
			writeNamedMedia(t, g, "legacy.mp4", videoBytes())
			return []muse.Media{{Filename: "legacy.mp4", Mime: "video/mp4", Kind: "video", Bytes: int64(len(videoBytes()))}}, nil
		}
		writeNamedMedia(t, g, "legacy.png", imageBytes(t))
		return []muse.Media{{Filename: "legacy.png", Mime: "image/png", Kind: "image", Bytes: int64(len(imageBytes(t)))}}, nil
	}
	image := mediaRequest(g, "POST", "/v1/images/generations", []byte(`{"model":"muse-image","prompt":"still"}`), "application/json", "owner-a", "")
	imageBody := responseMap(t, image)
	if image.Code != 409 || imageBody["error"].(map[string]any)["code"] != "media_type_mismatch" || imageBody["output_contract"] != "mismatched" || imageBody["data"] != nil {
		t.Fatalf("legacy image mismatch was hidden: %d %v", image.Code, imageBody)
	}
	video := mediaRequest(g, "POST", "/v1/videos", []byte(`{"model":"muse-video","prompt":"move"}`), "application/json", "owner-a", "legacy-video")
	if video.Code != 202 {
		t.Fatal(video.Body.String())
	}
	videoID := responseMap(t, video)["id"].(string)
	waitVideo(t, g, videoID, "failed")
	status := responseMap(t, mediaRequest(g, "GET", "/v1/videos/"+videoID, nil, "", "owner-a", ""))
	if status["error"].(map[string]any)["code"] != "media_type_mismatch" || status["output_contract"] != "mismatched" || status["status"] != "failed" {
		t.Fatalf("legacy video mismatch stayed unknown: %v", status)
	}
	if mediaRequest(g, "GET", "/v1/videos/"+videoID+"/content", nil, "", "owner-a", "").Code != 409 {
		t.Fatal("mismatched image was served as completed video content")
	}
	observed := status["observed_media"].([]any)[0].(map[string]any)
	if observed["kind"] != "image" || observed["mime"] != "image/png" {
		t.Fatalf("legacy video did not name the image artifact: %v", observed)
	}
}
