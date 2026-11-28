package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

type fakeAttachmentChat struct {
	*fakeMediaClient
	fileCalls atomic.Int32
	files     []muse.Attachment
	fileFn    func(context.Context, func(string)) (*muse.ChatResult, error)
}

func (f *fakeAttachmentChat) ChatWithFiles(ctx context.Context, _ *muse.Account, prompt string, refs []muse.RefImage, files []muse.Attachment, delta func(string)) (*muse.ChatResult, error) {
	f.fileCalls.Add(1)
	f.mu.Lock()
	f.prompt, f.refs, f.files = prompt, refs, files
	f.mu.Unlock()
	if f.fileFn != nil {
		return f.fileFn(ctx, delta)
	}
	if delta != nil {
		delta("file answer")
	}
	return &muse.ChatResult{Text: "file answer"}, nil
}

func attachmentChatFixture(t *testing.T) (*gateway, *fakeAttachmentChat) {
	t.Helper()
	g, old := mediaFixture(t)
	client := &fakeAttachmentChat{fakeMediaClient: old}
	g.client = client
	return g, client
}

func attachmentUpload(t *testing.T, g *gateway, owner, name, mediaType, purpose string, data []byte, purposeFirst bool) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if purposeFirst {
		writer.WriteField("purpose", purpose)
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="file"; filename="`+name+`"`)
	header.Set("Content-Type", mediaType)
	part, err := writer.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	part.Write(data)
	if !purposeFirst {
		writer.WriteField("purpose", purpose)
	}
	writer.Close()
	return mediaRequest(g, "POST", "/v1/files", body.Bytes(), writer.FormDataContentType(), owner, "")
}

func attachmentChatBody(stream bool, parts ...map[string]any) []byte {
	content := []any{map[string]any{"type": "text", "text": "Read the attached content."}}
	for _, part := range parts {
		content = append(content, part)
	}
	value, _ := json.Marshal(map[string]any{"model": modelName, "stream": stream, "messages": []any{map[string]any{"role": "user", "content": content}}})
	return value
}

func TestAttachmentHTTPUploadPurposesOwnershipAndGenerationIsolation(t *testing.T) {
	g, client := attachmentChatFixture(t)
	for index, tc := range []struct {
		name, mime string
		data       []byte
	}{
		{"sample.pdf", "application/pdf", attachmentPDFFixture()},
		{"sample.wav", "audio/wav", attachmentWAVFixture(8)},
		{"sample.mp3", "audio/mpeg", attachmentMP3Fixture()},
		{"sample.mp4", "video/mp4", attachmentMP4Fixture("vide")},
	} {
		purpose := "user_data"
		if index%2 != 0 {
			purpose = "assistants"
		}
		upload := attachmentUpload(t, g, "owner-a", tc.name, tc.mime, purpose, tc.data, index%2 == 0)
		if upload.Code != 200 {
			t.Fatalf("%s upload=%d %s", tc.name, upload.Code, upload.Body.String())
		}
		object := responseMap(t, upload)
		id := object["id"].(string)
		if object["mime_type"] != tc.mime || object["purpose"] != purpose {
			t.Fatalf("wrong stored type/purpose: %+v", object)
		}
		own := mediaRequest(g, "GET", "/v1/files/"+id+"/content", nil, "", "owner-a", "")
		if own.Code != 200 || !bytes.Equal(own.Body.Bytes(), tc.data) {
			t.Fatal("uploaded attachment original bytes unavailable")
		}
		if other := mediaRequest(g, "GET", "/v1/files/"+id+"/content", nil, "", "owner-b", ""); other.Code != 404 {
			t.Fatal("attachment crossed owner boundary")
		}
		for _, endpoint := range []string{"/v1/images/edits", "/v1/videos"} {
			model := "muse-image"
			if endpoint == "/v1/videos" {
				model = "muse-video"
			}
			body, _ := json.Marshal(map[string]any{"model": model, "prompt": "Do not accept a document or media file as an image reference.", "input_reference": map[string]string{"file_id": id}})
			if got := mediaRequest(g, "POST", endpoint, body, "application/json", "owner-a", ""); got.Code != 400 {
				t.Fatalf("attachment became generation image reference: %s %d", endpoint, got.Code)
			}
		}
	}
	if client.calls.Load() != 0 || client.fileCalls.Load() != 0 || client.generateCalls.Load() != 0 {
		t.Fatal("upload/download or rejected generation submitted a model request")
	}
	for _, purpose := range []string{"vision", "unsupported"} {
		got := attachmentUpload(t, g, "owner-a", "document.pdf", "application/pdf", purpose, attachmentPDFFixture(), false)
		if got.Code != 400 && got.Code != 415 {
			t.Fatalf("document accepted for purpose %s: %d", purpose, got.Code)
		}
	}
	if got := attachmentUpload(t, g, "owner-a", "invalid.wav", "audio/wav", "user_data", []byte("not WAV"), false); got.Code != 415 {
		t.Fatalf("invalid attachment upload=%d", got.Code)
	}
	if got := attachmentUpload(t, g, "owner-a", "large.wav", "audio/wav", "user_data", attachmentWAVFixture(maxAttachmentBytes-42), true); got.Code != 400 {
		t.Fatalf("oversized inline attachment upload=%d", got.Code)
	}
}

func TestAttachmentHTTPChatJSONSSEAndFileIDUseNativeOptionalClient(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "JSON", true: "SSE"}[stream], func(t *testing.T) {
			g, client := attachmentChatFixture(t)
			wav := attachmentWAVFixture(8)
			upload := attachmentUpload(t, g, "owner-a", "probe.wav", "audio/wav", "user_data", wav, false)
			if upload.Code != 200 {
				t.Fatal("upload failed")
			}
			id := responseMap(t, upload)["id"].(string)
			body := attachmentChatBody(stream, map[string]any{"type": "file", "file": map[string]string{"file_id": id}})
			got := mediaRequest(g, "POST", "/v1/chat/completions", body, "application/json", "owner-a", "")
			if got.Code != 200 || got.Header().Get("X-Muse-Attachment-Mode") != "inline-file" || client.fileCalls.Load() != 1 || client.calls.Load() != 0 {
				t.Fatalf("file call not dispatched: %d %s", got.Code, got.Body.String())
			}
			client.mu.Lock()
			files, prompt := client.files, client.prompt
			client.mu.Unlock()
			if len(files) != 1 || files[0].Mime != "audio/wav" || files[0].Filename != "probe.wav" || !bytes.Equal(files[0].Data, wav) || !strings.Contains(prompt, "[attached file 1]") || strings.Contains(prompt, id) || strings.Contains(prompt, "workspace/") || strings.Contains(prompt, base64.StdEncoding.EncodeToString(wav)) {
				t.Fatal("file bytes were lost, converted into a path/prompt, or metadata was wrong")
			}
			if strings.Contains(got.Body.String(), "usage") {
				t.Fatal("attachment response invented token usage")
			}
			if stream && (!strings.Contains(got.Body.String(), `"finish_reason":"stop"`) || !strings.HasSuffix(got.Body.String(), "data: [DONE]\n\n")) {
				t.Fatal("attachment SSE missing real completion markers")
			}
			if !stream {
				object := responseMap(t, got)
				if object["model"] != modelName || object["object"] != "chat.completion" {
					t.Fatal("attachment JSON changed completion envelope")
				}
			}
		})
	}
}

func TestAttachmentHTTPDataURLAudioAndVideoKeepImageAndHistory(t *testing.T) {
	for _, tc := range []struct {
		kind, mime string
		data       []byte
	}{
		{"audio", "audio/wav", attachmentWAVFixture(8)},
		{"video", "video/mp4", attachmentMP4Fixture("vide")},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			g, client := attachmentChatFixture(t)
			dataURL := "data:" + tc.mime + ";base64," + base64.StdEncoding.EncodeToString(tc.data)
			part := map[string]any{"type": "video_url", "video_url": map[string]string{"url": dataURL}}
			if tc.kind == "audio" {
				part = map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": base64.StdEncoding.EncodeToString(tc.data), "format": "wav"}}
			}
			image := imageBytes(t)
			body := attachmentChatBody(false, map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)}}, part)
			var request map[string]any
			json.Unmarshal(body, &request)
			request["messages"] = append([]any{map[string]any{"role": "system", "content": "preserved system context"}, map[string]any{"role": "user", "content": "earlier user"}, map[string]any{"role": "assistant", "content": "earlier answer"}}, request["messages"].([]any)...)
			body, _ = json.Marshal(request)
			got := mediaRequest(g, "POST", "/v1/chat/completions", body, "application/json", "owner-a", "")
			if got.Code != 200 || client.fileCalls.Load() != 1 {
				t.Fatalf("data URL dispatch=%d %s", got.Code, got.Body.String())
			}
			client.mu.Lock()
			prompt, refs, files := client.prompt, client.refs, client.files
			client.mu.Unlock()
			if len(refs) != 1 || len(files) != 1 || !bytes.Equal(refs[0].Data, image) || !bytes.Equal(files[0].Data, tc.data) || !strings.Contains(prompt, "preserved system context") || !strings.Contains(prompt, "earlier answer") || !strings.Contains(prompt, "[attached image 1]") || !strings.Contains(prompt, "[attached file 1]") {
				t.Fatal("history, image or file content discarded")
			}
		})
	}
}

func TestAttachmentHTTPInvalidInputNeverCallsEitherChatOrGeneration(t *testing.T) {
	g, client := attachmentChatFixture(t)
	upload := attachmentUpload(t, g, "owner-a", "probe.wav", "audio/wav", "user_data", attachmentWAVFixture(8), false)
	id := responseMap(t, upload)["id"].(string)
	for _, tc := range []struct{ name, body, owner string }{
		{"wrong owner", string(attachmentChatBody(false, map[string]any{"type": "file", "file": map[string]string{"file_id": id}})), "owner-b"},
		{"container spoof", string(attachmentChatBody(false, map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte("not WAV")), "format": "wav"}})), "owner-a"},
		{"unknown nested field", `{"model":"muse-default","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"abc","format":"wav","seed":1}}]}]}`, "owner-a"},
		{"unknown top field", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}],"tools":[]}`, "owner-a"},
		{"sampling", `{"model":"muse-default","messages":[{"role":"user","content":"hello"}],"temperature":0}`, "owner-a"},
		{"file in assistant role", `{"model":"muse-default","messages":[{"role":"assistant","content":[{"type":"file","file":{"file_id":"` + id + `"}}]},{"role":"user","content":"next"}]}`, "owner-a"},
	} {
		got := mediaRequest(g, "POST", "/v1/chat/completions", []byte(tc.body), "application/json", tc.owner, "")
		want := 400
		if tc.name == "container spoof" {
			want = 415
		}
		if got.Code != want || got.Header().Get("X-Muse-Attachment-Mode") != "" {
			t.Fatalf("%s was not rejected before dispatch: %d %s", tc.name, got.Code, got.Body.String())
		}
	}
	if client.fileCalls.Load() != 0 || client.calls.Load() != 0 || client.generateCalls.Load() != 0 {
		t.Fatal("invalid input reached model")
	}
}

func TestAttachmentHTTPCombinedImageAndFileLimits(t *testing.T) {
	g, client := attachmentChatFixture(t)
	image := imageBytes(t)
	part := map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)}}
	file := map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": base64.StdEncoding.EncodeToString(attachmentWAVFixture(8)), "format": "wav"}}
	tooMany := attachmentChatBody(false, part, part, part, part, file)
	if got := mediaRequest(g, "POST", "/v1/chat/completions", tooMany, "application/json", "owner-a", ""); got.Code != 400 {
		t.Fatal("combined five references accepted")
	}
	largeImage := append(append([]byte{}, image...), make([]byte, (8<<20)-len(image))...)
	largePart := map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(largeImage)}}
	tooLarge := attachmentChatBody(false, largePart, largePart, largePart, file)
	if got := mediaRequest(g, "POST", "/v1/chat/completions", tooLarge, "application/json", "owner-a", ""); got.Code != 400 {
		t.Fatalf("combined raw bytes exceeded 24MiB: %d", got.Code)
	}
	if client.fileCalls.Load() != 0 || client.calls.Load() != 0 {
		t.Fatal("combined limits reached model")
	}
}

func TestAttachmentHTTPKeepsLegacyDispatchAndRejectsMissingCapability(t *testing.T) {
	g, client := attachmentChatFixture(t)
	plain := []byte(`{"model":"muse-default","messages":[{"role":"user","content":"hello"}]}`)
	got := mediaRequest(g, "POST", "/v1/chat/completions", plain, "application/json", "owner-a", "")
	if got.Code != 200 || client.calls.Load() != 1 || client.fileCalls.Load() != 0 || got.Header().Get("X-Muse-Attachment-Mode") != "" {
		t.Fatal("legacy text request changed dispatch")
	}
	legacy, original := mediaFixture(t)
	part := map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": base64.StdEncoding.EncodeToString(attachmentWAVFixture(8)), "format": "wav"}}
	got = mediaRequest(legacy, "POST", "/v1/chat/completions", attachmentChatBody(false, part), "application/json", "owner-a", "")
	if got.Code != 501 || original.calls.Load() != 0 {
		t.Fatal("unsupported client silently fell back to text-only Chat")
	}
}

func TestAttachmentHTTPNoRetryErrorDoesNotReplay(t *testing.T) {
	g, client := attachmentChatFixture(t)
	client.fileFn = func(context.Context, func(string)) (*muse.ChatResult, error) {
		return nil, &muse.NoRetry{Err: errors.New("synthetic-private-upstream-body")}
	}
	part := map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": base64.StdEncoding.EncodeToString(attachmentWAVFixture(8)), "format": "wav"}}
	got := mediaRequest(g, "POST", "/v1/chat/completions", attachmentChatBody(false, part), "application/json", "owner-a", "")
	if got.Code != 409 || client.fileCalls.Load() != 1 || client.calls.Load() != 0 || strings.Contains(got.Body.String(), "synthetic-private") || got.Header().Get("X-Should-Retry") != "false" {
		t.Fatal("attachment NoRetry was replayed or exposed an error body")
	}
}
