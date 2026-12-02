package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

type generateClient interface {
	Generate(context.Context, *muse.Account, muse.GenRequest) ([]muse.Media, error)
}
type mediaService struct {
	gateway                            *gateway
	generator                          generateClient
	root, mediaDir, filesDir, tasksDir string
	imageTasksDir                      string
	billingReceiptsDir                 string
	mu                                 sync.Mutex
	files                              map[string]*storedMediaFile
	jobs                               map[string]*videoJob
	idempotency                        map[string]string
	imageJobs                          map[string]*imageJob
	billingRejections                  map[string]*billingRejection
	fetchImage                         func(context.Context, string) ([]byte, string, error)
}
type storedMediaFile struct {
	ID            string  `json:"id"`
	Owner         string  `json:"owner_hash"`
	Filename      string  `json:"filename"`
	DiskName      string  `json:"disk_name"`
	Generated     bool    `json:"generated"`
	Mime          string  `json:"mime_type"`
	Bytes         int64   `json:"bytes"`
	Purpose       string  `json:"purpose"`
	CreatedAt     int64   `json:"created_at"`
	Width         int     `json:"width,omitempty"`
	Height        int     `json:"height,omitempty"`
	Seconds       float64 `json:"seconds,omitempty"`
	BillingTaskID string  `json:"billing_task_id,omitempty"`
}

var fileIDPattern = regexp.MustCompile(`^file-[0-9a-f]{48}$`)
var videoIDPattern = regexp.MustCompile(`^video-[0-9a-f]{48}$`)

func (g *gateway) enableMedia(root string) error {
	generator, ok := g.client.(generateClient)
	if !ok {
		return errors.New("media generator is unavailable")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	service := &mediaService{gateway: g, generator: generator, root: absolute, mediaDir: filepath.Join(absolute, "media"), filesDir: filepath.Join(absolute, "uploads"), tasksDir: filepath.Join(absolute, "video-tasks"), files: map[string]*storedMediaFile{}, jobs: map[string]*videoJob{}, idempotency: map[string]string{}, fetchImage: fetchPublicImage}
	service.imageTasksDir, service.imageJobs = filepath.Join(absolute, "image-tasks"), map[string]*imageJob{}
	service.billingReceiptsDir, service.billingRejections = filepath.Join(absolute, "billing-rejections"), map[string]*billingRejection{}
	for _, dir := range []string{service.mediaDir, service.filesDir, service.tasksDir, service.imageTasksDir, service.billingReceiptsDir} {
		if os.MkdirAll(dir, 0700) != nil {
			return errors.New("media data directory is unavailable")
		}
	}
	if err = service.loadFiles(); err != nil {
		return err
	}
	if err = service.loadJobs(); err != nil {
		return err
	}
	if err = service.loadImageJobs(); err != nil {
		return err
	}
	if err = service.loadBillingRejections(); err != nil {
		return err
	}
	g.media = service
	return nil
}

func atomicMediaJSON(path string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	if err = file.Chmod(0600); err == nil {
		_, err = file.Write(encoded)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp, path)
}

func (ms *mediaService) loadFiles() error {
	entries, err := os.ReadDir(ms.filesDir)
	if err != nil {
		return errors.New("media index is unavailable")
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !fileIDPattern.MatchString(id) {
			continue
		}
		encoded, err := os.ReadFile(filepath.Join(ms.filesDir, entry.Name()))
		if err != nil {
			return errors.New("media index is unavailable")
		}
		var record storedMediaFile
		if json.Unmarshal(encoded, &record) != nil || record.ID != id || !safeDiskName(record.DiskName) || !validBillingTask(record.BillingTaskID) {
			return errors.New("media index is invalid")
		}
		ms.files[id] = &record
	}
	return nil
}

func safeDiskName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, "/\\:\x00")
}
func (ms *mediaService) filePath(record *storedMediaFile) (string, error) {
	if record == nil || !safeDiskName(record.DiskName) {
		return "", errors.New("media file is unavailable")
	}
	dir := ms.filesDir
	if record.Generated {
		dir = ms.mediaDir
	}
	path := filepath.Join(dir, record.DiskName)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("media file is unavailable")
	}
	return path, nil
}
func (ms *mediaService) getFile(id, owner string) *storedMediaFile {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	record := ms.files[id]
	if record == nil || record.Owner != owner {
		return nil
	}
	copy := *record
	return &copy
}
func fileObject(record *storedMediaFile) map[string]any {
	value := map[string]any{"id": record.ID, "object": "file", "bytes": record.Bytes, "filename": record.Filename, "purpose": record.Purpose, "mime_type": record.Mime, "created_at": record.CreatedAt}
	addMediaMetadata(value, record.Width, record.Height, record.Seconds)
	addBillingTask(value, record.BillingTaskID)
	return value
}

func addMediaMetadata(value map[string]any, width, height int, seconds float64) {
	if width > 0 {
		value["width"] = width
	}
	if height > 0 {
		value["height"] = height
	}
	if seconds > 0 && !math.IsInf(seconds, 0) {
		value["seconds"] = seconds
	}
}

func (ms *mediaService) saveUpload(owner, name, purpose string, data []byte, mediaType string) (*storedMediaFile, error) {
	id := "file-" + randomID()
	extension := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/gif": ".gif", "application/pdf": ".pdf", "audio/wav": ".wav", "audio/mpeg": ".mp3", "video/mp4": ".mp4"}[mediaType]
	if extension == "" {
		return nil, inputError("unsupported_image_type")
	}
	if !strings.HasPrefix(mediaType, "image/") {
		if purpose != "user_data" && purpose != "assistants" {
			return nil, inputError("unsupported_file_purpose")
		}
		if _, err := validateAttachmentData(data, mediaType); err != nil {
			return nil, err
		}
	}
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "" || name == "." {
		name = "image" + extension
	}
	record := &storedMediaFile{ID: id, Owner: owner, Filename: name, DiskName: id + extension, Mime: mediaType, Bytes: int64(len(data)), Purpose: purpose, CreatedAt: time.Now().Unix()}
	path := filepath.Join(ms.filesDir, record.DiskName)
	if os.WriteFile(path, data, 0600) != nil {
		return nil, errors.New("media storage failed")
	}
	if atomicMediaJSON(filepath.Join(ms.filesDir, id+".json"), record) != nil {
		os.Remove(path)
		return nil, errors.New("media storage failed")
	}
	ms.mu.Lock()
	ms.files[id] = record
	ms.mu.Unlock()
	return record, nil
}

func (ms *mediaService) registerOutput(owner string, output muse.Media, billingTasks ...string) (*storedMediaFile, error) {
	billingTask := ""
	if len(billingTasks) > 0 {
		billingTask = billingTasks[0]
	}
	if len(billingTasks) > 1 || !validBillingTask(billingTask) {
		return nil, inputError("invalid_billing_task")
	}
	if !safeDiskName(output.Filename) {
		return nil, errors.New("media output is unavailable")
	}
	path := filepath.Join(ms.mediaDir, output.Filename)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 512<<20 {
		return nil, errors.New("media output is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("media output is unavailable")
	}
	header := make([]byte, 512)
	count, _ := file.Read(header)
	actual := http.DetectContentType(header[:count])
	if (strings.HasPrefix(output.Mime, "video/") && !strings.HasPrefix(actual, "video/")) || (strings.HasPrefix(output.Mime, "image/") && !strings.HasPrefix(actual, "image/")) {
		file.Close()
		return nil, errors.New("media output type is invalid")
	}
	record := &storedMediaFile{ID: "file-" + randomID(), Owner: owner, Filename: output.Filename, DiskName: output.Filename, Generated: true, Mime: actual, Bytes: info.Size(), Purpose: "generated", CreatedAt: time.Now().Unix()}
	record.BillingTaskID = billingTask
	record.Width, record.Height = max(output.Width, 0), max(output.Height, 0)
	if output.Seconds > 0 && !math.IsInf(output.Seconds, 0) {
		record.Seconds = output.Seconds
	}
	if actual == "video/mp4" {
		// The stored file is authoritative. Never retain a supplied duration
		// when MP4 track metadata is absent, incomplete or fragmented.
		record.Width, record.Height, record.Seconds = mp4VideoMetadata(file, info.Size())
	}
	file.Close()
	if atomicMediaJSON(filepath.Join(ms.filesDir, record.ID+".json"), record) != nil {
		return nil, errors.New("media storage failed")
	}
	ms.mu.Lock()
	ms.files[record.ID] = record
	ms.mu.Unlock()
	return record, nil
}

func (ms *mediaService) resolveReferences(ctx context.Context, owner string, sources []referenceSource) ([]muse.RefImage, error) {
	if len(sources) > muse.MaxRefImages {
		return nil, inputError("too_many_references")
	}
	refs := make([]muse.RefImage, 0, len(sources))
	total := 0
	for _, source := range sources {
		var data []byte
		var mediaType string
		var err error
		switch {
		case source.Data != nil:
			data = source.Data
			mediaType, err = validateImage(data, source.Mime)
		case fileIDPattern.MatchString(source.Value):
			record := ms.getFile(source.Value, owner)
			if record == nil || !strings.HasPrefix(record.Mime, "image/") {
				return nil, inputError("reference_unavailable")
			}
			path, pathErr := ms.filePath(record)
			if pathErr != nil {
				return nil, inputError("reference_unavailable")
			}
			file, openErr := os.Open(path)
			if openErr != nil {
				return nil, inputError("reference_unavailable")
			}
			data, err = io.ReadAll(io.LimitReader(file, muse.MaxRefImageBytes+1))
			file.Close()
			if err == nil {
				mediaType, err = validateImage(data, record.Mime)
			}
		case strings.HasPrefix(source.Value, "https:"):
			if _, err = validateReferenceURL(source.Value); err != nil {
				return nil, err
			}
			data, mediaType, err = ms.fetchImage(ctx, source.Value)
		default:
			data, mediaType, err = decodeImageReference(source.Value)
		}
		if err != nil {
			return nil, err
		}
		total += len(data)
		if total > muse.MaxRefTotalBytes {
			return nil, inputError("references_too_large")
		}
		refs = append(refs, muse.RefImage{Data: data, Mime: mediaType})
	}
	return refs, nil
}

func (g *gateway) mediaRoutes(w http.ResponseWriter, r *http.Request) {
	if !g.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, 401, "invalid_api_key", "A valid local gateway API key is required.")
		return
	}
	ms := g.media
	if ms == nil {
		writeError(w, 503, "media_unavailable", "Media storage is not configured.")
		return
	}
	switch {
	case r.URL.Path == "/v1/videos":
		ms.createVideo(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/videos/"):
		ms.videoResource(w, r)
	case r.URL.Path == "/v1/files":
		ms.uploadFile(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/files/"):
		ms.fileResource(w, r)
	case r.URL.Path == "/v1/images/generations" || r.URL.Path == "/v1/images/edits":
		ms.generateImages(w, r)
	default:
		writeError(w, 404, "not_found", "Unknown media route.")
	}
}

func (ms *mediaService) uploadFile(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 12<<20)
	reader, err := r.MultipartReader()
	if err != nil {
		mediaError(w, inputError("invalid_multipart"))
		return
	}
	var data []byte
	var name, mediaType, declared string
	purpose := "vision"
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			mediaError(w, inputError("invalid_multipart"))
			return
		}
		if part.FormName() == "file" && part.FileName() != "" && data == nil {
			name = part.FileName()
			declared = part.Header.Get("Content-Type")
			data, err = io.ReadAll(io.LimitReader(part, muse.MaxRefImageBytes+1))
			part.Close()
			if err != nil {
				mediaError(w, err)
				return
			}
		} else if part.FormName() == "purpose" && part.FileName() == "" {
			body, _ := io.ReadAll(io.LimitReader(part, 128))
			purpose = string(body)
			part.Close()
			if purpose != "vision" && purpose != "assistants" && purpose != "user_data" {
				mediaError(w, inputError("unsupported_file_purpose"))
				return
			}
		} else {
			part.Close()
			mediaError(w, inputError("unsupported_file_field"))
			return
		}
	}
	if data == nil {
		mediaError(w, inputError("image_file_required"))
		return
	}
	if strings.HasPrefix(http.DetectContentType(data), "image/") || purpose == "vision" {
		mediaType, err = validateImage(data, declared)
	} else {
		mediaType, err = validateAttachmentData(data, declared)
	}
	if err != nil {
		mediaError(w, err)
		return
	}
	record, err := ms.saveUpload(ownerHash(r), name, purpose, data, mediaType)
	if err != nil {
		writeError(w, 500, "media_store_error", "The file could not be stored.")
		return
	}
	writeJSON(w, 200, fileObject(record))
}

func (ms *mediaService) fileResource(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/files/"), "/")
	if len(parts) < 1 || len(parts) > 2 || !fileIDPattern.MatchString(parts[0]) || (len(parts) == 2 && parts[1] != "content") {
		writeError(w, 404, "not_found", "File not found.")
		return
	}
	record := ms.getFile(parts[0], ownerHash(r))
	if record == nil {
		writeError(w, 404, "not_found", "File not found.")
		return
	}
	if !billingTaskMatches(w, r, record.BillingTaskID) {
		return
	}
	if len(parts) == 1 {
		writeJSON(w, 200, fileObject(record))
		return
	}
	ms.serveFile(w, r, record)
}
func (ms *mediaService) serveFile(w http.ResponseWriter, r *http.Request, record *storedMediaFile) {
	path, err := ms.filePath(record)
	if err != nil {
		writeError(w, 404, "media_file_missing", "Media content is unavailable.")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		writeError(w, 404, "media_file_missing", "Media content is unavailable.")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		writeError(w, 404, "media_file_missing", "Media content is unavailable.")
		return
	}
	w.Header().Set("Content-Type", record.Mime)
	if record.BillingTaskID != "" {
		w.Header().Set(billingTaskHeader, record.BillingTaskID)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": record.Filename}))
	http.ServeContent(w, r, record.Filename, info.ModTime(), file)
}

func (g *gateway) acquireMedia() (*muse.Account, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.account == nil {
		return nil, &mediaInputError{503, "upstream_auth_required"}
	}
	if g.busy {
		return nil, &mediaInputError{429, "gateway_busy"}
	}
	g.busy = true
	return g.account, nil
}
func (g *gateway) releaseMedia() { g.mu.Lock(); g.busy = false; g.mu.Unlock() }
func (g *gateway) mediaAuthError(err error) {
	if muse.KindOf(err) == muse.KindAuth {
		g.mu.Lock()
		g.account = nil
		g.state = "authentication_required"
		g.mu.Unlock()
	}
}

func (ms *mediaService) generateImages(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	input, err := parseMediaInput(w, r, "image")
	if err != nil {
		mediaError(w, err)
		return
	}
	if input.Async {
		mediaError(w, inputError("async_requires_creative_conversation"))
		return
	}
	if r.URL.Path == "/v1/images/edits" && len(input.Refs) == 0 {
		mediaError(w, inputError("reference_image_required"))
		return
	}
	owner := ownerHash(r)
	refs, err := ms.resolveReferences(r.Context(), owner, input.Refs)
	if err != nil {
		mediaError(w, err)
		return
	}
	account, err := ms.gateway.acquireMedia()
	if err != nil {
		mediaError(w, err)
		return
	}
	defer ms.gateway.releaseMedia()
	if ms.gateway.creativeHasKey(owner, r.Header.Get("Idempotency-Key")) {
		writeError(w, 409, "bound_operation_requires_context", "Query the original creative turn; no generation was submitted.")
		return
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" && r.Header.Get(billingTaskHeader) == "" {
		ms.mu.Lock()
		associated := false
		for _, job := range ms.imageJobs {
			associated = associated || job.Owner == owner && job.Idempotency == idempotencyHash(owner, key)
		}
		ms.mu.Unlock()
		if associated {
			writeError(w, 409, "billing_task_conflict", "The original image operation has a billing association.")
			return
		}
	}
	var billingJob *imageJob
	if billingTask := r.Header.Get(billingTaskHeader); billingTask != "" {
		var fresh bool
		billingJob, fresh, err = ms.beginImageJob(owner, billingTask, billingFingerprint(r.URL.Path+"\x00"+mediaFingerprint(input), billingTask), r.Header.Get("Idempotency-Key"))
		if err != nil {
			mediaError(w, err)
			return
		}
		if !fresh {
			if billingJob.State != "completed" {
				writeError(w, 409, "original_image_pending", "Query the original billing task; generation was not replayed.")
				return
			}
			result, err := ms.imageJobResult(billingJob, input.ResponseFormat)
			if err != nil {
				writeError(w, 503, "media_output_unavailable", "Original image output is unavailable.")
				return
			}
			writeJSON(w, 200, result)
			return
		}
	}
	prompt := mediaIntentPrompt(input.Prompt, "image", input.N, len(refs))
	requestStarted := time.Now()
	outputs, err := ms.generator.Generate(r.Context(), account, muse.GenRequest{Kind: "image", Prompt: prompt, Refs: refs, N: input.N})
	if err != nil {
		logGatewayFailureForRequest(r, "image_generate", time.Since(requestStarted), err)
		ms.gateway.mediaAuthError(err)
		if billingJob != nil {
			state := "failed"
			var unknown *muse.NoRetry
			if errors.As(err, &unknown) || r.Context().Err() != nil {
				state = "unknown"
			}
			_ = ms.finishImageJob(billingJob, state, nil)
		}
		mediaError(w, err)
		return
	}
	data := []map[string]any{}
	fileIDs := []string{}
	for _, output := range outputs {
		if !strings.HasPrefix(output.Mime, "image/") {
			continue
		}
		record, err := ms.registerOutput(owner, output, r.Header.Get(billingTaskHeader))
		if err != nil {
			continue
		}
		item := map[string]any{"file_id": record.ID}
		addBillingTask(item, record.BillingTaskID)
		if input.ResponseFormat == "b64_json" {
			path, _ := ms.filePath(record)
			file, err := os.Open(path)
			if err != nil {
				continue
			}
			raw, err := io.ReadAll(io.LimitReader(file, 64<<20+1))
			file.Close()
			if err != nil || len(raw) > 64<<20 {
				continue
			}
			item["b64_json"] = base64.StdEncoding.EncodeToString(raw)
		} else {
			item["url"] = "/v1/files/" + record.ID + "/content"
		}
		data = append(data, item)
		fileIDs = append(fileIDs, record.ID)
	}
	if len(data) == 0 {
		if billingJob != nil {
			_ = ms.finishImageJob(billingJob, "unknown", nil)
		}
		writeError(w, 409, "media_output_unavailable", "The task may have generated output, but no usable image was retrieved; do not replay automatically.")
		return
	}
	if billingJob != nil && ms.finishImageJob(billingJob, "completed", fileIDs) != nil {
		writeError(w, 503, "media_store_error", "The original image outcome could not be saved; do not regenerate.")
		return
	}
	result := map[string]any{"created": time.Now().Unix(), "data": data}
	addBillingTask(result, r.Header.Get(billingTaskHeader))
	writeJSON(w, 200, result)
}

func idempotencyHash(owner, key string) string {
	sum := sha256.Sum256([]byte(owner + "\x00" + key))
	return hex.EncodeToString(sum[:])
}
