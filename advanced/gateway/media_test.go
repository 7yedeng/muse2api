package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"mime/multipart"
	"net/http/httptest"
	"net/netip"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

type fakeMediaClient struct {
	fakeChat
	mu            sync.Mutex
	generateCalls atomic.Int32
	generate      func(context.Context, muse.GenRequest) ([]muse.Media, error)
	prompt        string
	refs          []muse.RefImage
}

func (f *fakeMediaClient) Generate(ctx context.Context, _ *muse.Account, request muse.GenRequest) ([]muse.Media, error) {
	f.generateCalls.Add(1)
	f.mu.Lock()
	f.refs = request.Refs
	f.mu.Unlock()
	return f.generate(ctx, request)
}
func (f *fakeMediaClient) Chat(ctx context.Context, account *muse.Account, prompt string, refs []muse.RefImage, delta func(string)) (*muse.ChatResult, error) {
	f.mu.Lock()
	f.prompt = prompt
	f.refs = refs
	f.mu.Unlock()
	return f.fakeChat.Chat(ctx, account, prompt, refs, delta)
}

func imageBytes(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	if png.Encode(&out, image.NewRGBA(image.Rect(0, 0, 8, 6))) != nil {
		t.Fatal("PNG fixture failed")
	}
	return out.Bytes()
}
func videoBytes() []byte {
	// MIME/routing fixture only; these bytes contain no playable video track.
	return []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm', 0, 0, 0, 8, 'm', 'd', 'a', 't'}
}
func mediaFixture(t *testing.T) (*gateway, *fakeMediaClient) {
	t.Helper()
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := &fakeMediaClient{}
	g := newGateway(ctx, testKey, client, func(context.Context, login.Options) (*login.Result, error) {
		return nil, errors.New("login is not part of media test")
	}, "direct")
	g.account = &muse.Account{ID: "synthetic-account"}
	g.state = "ready"
	if g.enableMedia(root) != nil {
		t.Fatal("media fixture storage failed")
	}
	client.generate = func(_ context.Context, request muse.GenRequest) ([]muse.Media, error) {
		name, mimeType, data := "sample.mp4", "video/mp4", videoBytes()
		if request.Kind == "image" {
			name, mimeType, data = "sample.png", "image/png", imageBytes(t)
		}
		if os.WriteFile(filepath.Join(g.media.mediaDir, name), data, 0600) != nil {
			return nil, errors.New("synthetic output failed")
		}
		return []muse.Media{{Filename: name, Mime: mimeType, Kind: request.Kind, Bytes: int64(len(data))}}, nil
	}
	return g, client
}
func mediaRequest(g *gateway, method, path string, body []byte, contentType, owner, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+listenAddress+path, bytes.NewReader(body))
	r.RemoteAddr = "127.0.0.1:32100"
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", contentType)
	if owner != "" {
		r.Header.Set("X-Muse-Owner", owner)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}
func responseMap(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var result map[string]any
	if json.Unmarshal(response.Body.Bytes(), &result) != nil {
		t.Fatalf("response not JSON, status=%d", response.Code)
	}
	return result
}
func waitVideo(t *testing.T, g *gateway, id, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		g.media.mu.Lock()
		state := g.media.jobs[id].State
		g.media.mu.Unlock()
		if state == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("video did not reach expected local test state")
}

func TestVideoTaskIdempotencyProgressAndOwnerIsolation(t *testing.T) {
	g, client := mediaFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	client.generate = func(ctx context.Context, request muse.GenRequest) ([]muse.Media, error) {
		request.OnProgress(100)
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		data := mp4MetadataFixture(1280, 720, 3.25)
		if os.WriteFile(filepath.Join(g.media.mediaDir, "completed.mp4"), data, 0600) != nil {
			return nil, errors.New("synthetic output failed")
		}
		return []muse.Media{{Filename: "completed.mp4", Mime: "video/mp4", Kind: "video", Width: 1280, Height: 720, Seconds: 3.25}}, nil
	}
	body := []byte(`{"model":"muse-video","prompt":"synthetic video"}`)
	created := mediaRequest(g, "POST", "/v1/videos", body, "application/json", "owner-a", "same-key")
	if created.Code != 202 {
		t.Fatalf("video create=%d %s", created.Code, created.Body.String())
	}
	id := responseMap(t, created)["id"].(string)
	<-started
	status := responseMap(t, mediaRequest(g, "GET", "/v1/videos/"+id, nil, "", "owner-a", ""))
	if status["progress"].(float64) >= 100 || status["state"] != "running" {
		t.Fatal("progress reached 100 before a file existed")
	}
	same := mediaRequest(g, "POST", "/v1/videos", body, "application/json", "owner-a", "same-key")
	if same.Code != 200 || responseMap(t, same)["id"] != id || client.generateCalls.Load() != 1 {
		t.Fatal("idempotent request replayed generation")
	}
	if mediaRequest(g, "POST", "/v1/videos", []byte(`{"model":"muse-video","prompt":"changed"}`), "application/json", "owner-a", "same-key").Code != 409 {
		t.Fatal("idempotency conflict accepted")
	}
	if mediaRequest(g, "POST", "/v1/videos", body, "application/json", "owner-a", "new-key").Code != 429 {
		t.Fatal("second generation exceeded global single concurrency")
	}
	if mediaRequest(g, "GET", "/v1/videos/"+id, nil, "", "owner-b", "").Code != 404 {
		t.Fatal("video crossed owner namespace")
	}
	if mediaRequest(g, "GET", "/v1/videos/"+id+"/content", nil, "", "owner-a", "").Code != 409 {
		t.Fatal("unready content was served")
	}
	close(release)
	waitVideo(t, g, id, "completed")
	content := mediaRequest(g, "GET", "/v1/videos/"+id+"/content", nil, "", "owner-a", "")
	if content.Code != 200 || !bytes.Equal(content.Body.Bytes(), mp4MetadataFixture(1280, 720, 3.25)) {
		t.Fatal("completed video file was not delivered")
	}
	final := responseMap(t, mediaRequest(g, "GET", "/v1/videos/"+id, nil, "", "owner-a", ""))
	if final["progress"] != float64(100) || !strings.HasPrefix(final["download_url"].(string), "/v1/videos/") {
		t.Fatal("completed result did not expose a relative authenticated download")
	}
	for _, result := range []map[string]any{final, responseMap(t, mediaRequest(g, "GET", "/v1/files/"+final["file_id"].(string), nil, "", "owner-a", ""))} {
		if result["width"] != float64(1280) || result["height"] != float64(720) || result["seconds"] != 3.25 {
			t.Fatal("SDK media metadata was not exposed accurately")
		}
	}
	if err := g.enableMedia(g.media.root); err != nil {
		t.Fatal("completed task metadata recovery failed")
	}
	restored := responseMap(t, mediaRequest(g, "GET", "/v1/videos/"+id, nil, "", "owner-a", ""))
	if restored["width"] != float64(1280) || restored["height"] != float64(720) || restored["seconds"] != 3.25 || client.generateCalls.Load() != 1 {
		t.Fatal("restart lost SDK metadata or replayed generation")
	}
}

func TestUnknownMediaMetadataIsOmitted(t *testing.T) {
	for _, result := range []map[string]any{fileObject(&storedMediaFile{}), videoObject(videoJob{State: "completed"}), videoObject(videoJob{State: "running", Width: 1280, Height: 720, Seconds: 3})} {
		for _, key := range []string{"width", "height", "seconds"} {
			if _, present := result[key]; present {
				t.Fatalf("unknown or unfinished metadata exposed %s", key)
			}
		}
	}
}

func TestVideoRestartMarksUnfinishedUnknownWithoutReplay(t *testing.T) {
	g, client := mediaFixture(t)
	ownerRequest := httptest.NewRequest("GET", "http://"+listenAddress+"/", nil)
	ownerRequest.Header.Set("X-Muse-Owner", "owner-a")
	owner := ownerHash(ownerRequest)
	job := &videoJob{ID: "video-" + randomID(), Owner: owner, Model: "muse-video", State: "running", Progress: 80, CreatedAt: time.Now().Unix(), Fingerprint: mediaFingerprint(mediaInput{Model: "muse-video", Prompt: "synthetic", N: 1, ResponseFormat: "url"}), Idempotency: idempotencyHash(owner, "same-key")}
	if g.media.persistJob(job) != nil {
		t.Fatal("test job persistence failed")
	}
	root := g.media.root
	if g.enableMedia(root) != nil {
		t.Fatal("task recovery failed")
	}
	status := responseMap(t, mediaRequest(g, "GET", "/v1/videos/"+job.ID, nil, "", "owner-a", ""))
	if status["state"] != "unknown" || client.generateCalls.Load() != 0 {
		t.Fatal("restart replayed an in-flight generation")
	}
	same := mediaRequest(g, "POST", "/v1/videos", []byte(`{"model":"muse-video","prompt":"synthetic"}`), "application/json", "owner-a", "same-key")
	if same.Code != 200 || responseMap(t, same)["id"] != job.ID || client.generateCalls.Load() != 0 {
		t.Fatal("recovered idempotency state resubmitted generation")
	}
}

func TestVideoNoRetryKeepsUnknownAndRedactsErrors(t *testing.T) {
	g, client := mediaFixture(t)
	client.generate = func(context.Context, muse.GenRequest) ([]muse.Media, error) {
		return nil, &muse.NoRetry{Err: errors.New("synthetic-secret-cookie")}
	}
	created := mediaRequest(g, "POST", "/v1/videos", []byte(`{"prompt":"synthetic"}`), "application/json", "owner-a", "")
	if created.Code != 202 {
		t.Fatal("video create failed")
	}
	id := responseMap(t, created)["id"].(string)
	waitVideo(t, g, id, "unknown")
	response := mediaRequest(g, "GET", "/v1/videos/"+id, nil, "", "owner-a", "")
	if strings.Contains(response.Body.String(), "synthetic-secret") || strings.Contains(response.Body.String(), "usage") || client.generateCalls.Load() != 1 {
		t.Fatal("unknown task leaked an error or was replayed")
	}
}

func uploadImage(t *testing.T, g *gateway, owner string, data []byte, mimeType string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="file"; filename="sample.png"`)
	header.Set("Content-Type", mimeType)
	part, _ := writer.CreatePart(header)
	part.Write(data)
	writer.Close()
	return mediaRequest(g, "POST", "/v1/files", body.Bytes(), writer.FormDataContentType(), owner, "")
}

func TestFilesImagesAndReferenceOwnership(t *testing.T) {
	g, client := mediaFixture(t)
	data := imageBytes(t)
	uploaded := uploadImage(t, g, "owner-a", data, "image/png")
	if uploaded.Code != 200 {
		t.Fatal("image upload failed")
	}
	id := responseMap(t, uploaded)["id"].(string)
	if mediaRequest(g, "GET", "/v1/files/"+id+"/content", nil, "", "owner-b", "").Code != 404 {
		t.Fatal("file crossed owner namespace")
	}
	if response := mediaRequest(g, "GET", "/v1/files/"+id+"/content", nil, "", "owner-a", ""); response.Code != 200 || !bytes.Equal(response.Body.Bytes(), data) {
		t.Fatal("uploaded original bytes were not preserved")
	}
	if uploadImage(t, g, "owner-a", []byte("%PDF-synthetic"), "application/pdf").Code != 415 || uploadImage(t, g, "owner-a", data, "image/jpeg").Code != 415 {
		t.Fatal("non-image or mismatched MIME was accepted")
	}
	body, _ := json.Marshal(map[string]any{"model": "muse-image", "prompt": "edit synthetic image", "input_reference": map[string]string{"file_id": id}})
	edited := mediaRequest(g, "POST", "/v1/images/edits", body, "application/json", "owner-a", "")
	if edited.Code != 200 {
		t.Fatalf("image edit=%d %s", edited.Code, edited.Body.String())
	}
	items := responseMap(t, edited)["data"].([]any)
	url := items[0].(map[string]any)["url"].(string)
	if !strings.HasPrefix(url, "/v1/files/") {
		t.Fatal("image URL was not a local relative content route")
	}
	if mediaRequest(g, "GET", url, nil, "", "owner-a", "").Code != 200 {
		t.Fatal("generated image content not served")
	}
	if mediaRequest(g, "POST", "/v1/images/edits", body, "application/json", "owner-b", "").Code != 400 {
		t.Fatal("another owner referenced a private file")
	}
	if client.generateCalls.Load() != 1 {
		t.Fatal("invalid image request invoked generation")
	}
}

func TestMultipartVideoAndMultimodalChatKeepAllInputs(t *testing.T) {
	g, client := mediaFixture(t)
	data := imageBytes(t)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	writer.WriteField("prompt", "animate this image")
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="input_reference"; filename="sample.png"`)
	header.Set("Content-Type", "image/png")
	part, _ := writer.CreatePart(header)
	part.Write(data)
	writer.Close()
	created := mediaRequest(g, "POST", "/v1/videos", body.Bytes(), writer.FormDataContentType(), "owner-a", "")
	if created.Code != 202 {
		t.Fatalf("multipart video=%d %s", created.Code, created.Body.String())
	}
	id := responseMap(t, created)["id"].(string)
	waitVideo(t, g, id, "completed")
	client.mu.Lock()
	refs := client.refs
	client.mu.Unlock()
	if len(refs) != 1 || !bytes.Equal(refs[0].Data, data) {
		t.Fatal("multipart reference was discarded")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		g.mu.Lock()
		busy := g.busy
		g.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(time.Millisecond)
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
	chatBody, _ := json.Marshal(map[string]any{"model": "muse-default", "messages": []any{map[string]any{"role": "system", "content": "synthetic system context"}, map[string]any{"role": "user", "content": "previous question"}, map[string]any{"role": "assistant", "content": "previous answer"}, map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "describe this picture"}, map[string]any{"type": "image_url", "image_url": map[string]string{"url": dataURL}}}}}})
	chat := mediaRequest(g, "POST", "/v1/chat/completions", chatBody, "application/json", "owner-a", "")
	if chat.Code != 200 {
		t.Fatalf("multimodal chat=%d %s", chat.Code, chat.Body.String())
	}
	client.mu.Lock()
	prompt, refs := client.prompt, client.refs
	client.mu.Unlock()
	if !strings.Contains(prompt, "synthetic system context") || !strings.Contains(prompt, "previous answer") || !strings.Contains(prompt, "describe this picture") || len(refs) != 1 || !bytes.Equal(refs[0].Data, data) || strings.Contains(prompt, "base64,") {
		t.Fatal("chat history or image was silently discarded or inlined as raw data")
	}
}

func TestReferenceSafetyAndLimitsRejectBeforeGeneration(t *testing.T) {
	for _, raw := range []string{"http://example.com/a.png", "https://localhost/a.png", "https://127.0.0.1/a.png", "https://169.254.169.254/latest", "https://100.100.100.200/latest", "https://168.63.129.16/a", "https://[::1]/a", "https://user:pass@example.com/a", "https://example.com:8443/a"} {
		if _, err := validateReferenceURL(raw); err == nil {
			t.Fatal("unsafe reference URL accepted")
		}
	}
	for _, raw := range []string{"10.0.0.1", "192.168.1.1", "172.16.0.1", "100.64.1.1", "169.254.1.1", "::ffff:127.0.0.1", "fc00::1"} {
		if publicReferenceIP(netip.MustParseAddr(raw)) {
			t.Fatal("private DNS target accepted")
		}
	}
	g, client := mediaFixture(t)
	var fetches atomic.Int32
	g.media.fetchImage = func(context.Context, string) ([]byte, string, error) {
		fetches.Add(1)
		return imageBytes(t), "image/png", nil
	}
	body := []byte(`{"model":"muse-video","prompt":"synthetic","input_reference":"https://127.0.0.1/secret"}`)
	if mediaRequest(g, "POST", "/v1/videos", body, "application/json", "owner-a", "").Code != 400 || fetches.Load() != 0 {
		t.Fatal("unsafe URL reached downloader")
	}
	for _, body := range []string{`{"model":"muse-video","prompt":"synthetic","seconds":3}`, `{"model":"muse-image","prompt":"synthetic","size":"1024x1024"}`, `{"model":"muse-video","prompt":"synthetic","input_reference":["a","b","c","d","e"]}`} {
		path := "/v1/videos"
		if strings.Contains(body, "muse-image") {
			path = "/v1/images/generations"
		}
		if mediaRequest(g, "POST", path, []byte(body), "application/json", "owner-a", "").Code != 400 {
			t.Fatal("unsupported generation control or excessive reference count accepted")
		}
	}
	if client.generateCalls.Load() != 0 {
		t.Fatal("invalid request reached generation")
	}
	data := imageBytes(t)
	if _, _, err := decodeImageReference("data:image/png;base64," + base64.StdEncoding.EncodeToString(append(data, make([]byte, muse.MaxRefImageBytes)...))); err == nil {
		t.Fatal("oversized decoded image accepted")
	}
	large := append(data, make([]byte, (8<<20)+1-len(data))...)
	if _, err := g.media.resolveReferences(context.Background(), "owner", []referenceSource{{Data: large, Mime: "image/png"}, {Data: large, Mime: "image/png"}, {Data: large, Mime: "image/png"}}); err == nil {
		t.Fatal("decoded references exceeded 24 MiB total")
	}
}
