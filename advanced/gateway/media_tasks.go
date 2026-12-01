package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

type videoJob struct {
	ID           string  `json:"id"`
	Owner        string  `json:"owner_hash"`
	Model        string  `json:"model"`
	State        string  `json:"state"`
	Progress     int     `json:"progress"`
	CreatedAt    int64   `json:"created_at"`
	CompletedAt  int64   `json:"completed_at,omitempty"`
	ErrorCode    string  `json:"error_code,omitempty"`
	OutputFile   string  `json:"output_file,omitempty"`
	Fingerprint  string  `json:"fingerprint"`
	Idempotency  string  `json:"idempotency_hash,omitempty"`
	Width        int     `json:"width,omitempty"`
	Height       int     `json:"height,omitempty"`
	Seconds      float64 `json:"seconds,omitempty"`
	ObservedMime string  `json:"observed_mime,omitempty"`
}

func (ms *mediaService) persistJob(job *videoJob) error {
	return atomicMediaJSON(filepath.Join(ms.tasksDir, job.ID+".json"), job)
}
func (ms *mediaService) loadJobs() error {
	entries, err := os.ReadDir(ms.tasksDir)
	if err != nil {
		return errors.New("video task store is unavailable")
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !videoIDPattern.MatchString(id) {
			continue
		}
		encoded, err := os.ReadFile(filepath.Join(ms.tasksDir, entry.Name()))
		if err != nil {
			return errors.New("video task store is unavailable")
		}
		var job videoJob
		if json.Unmarshal(encoded, &job) != nil || job.ID != id {
			return errors.New("video task metadata is invalid")
		}
		changed := false
		if job.State == "queued" || job.State == "running" {
			job.State = "unknown"
			job.ErrorCode = "interrupted_before_outcome_known"
			if job.Progress >= 100 {
				job.Progress = 99
			}
			changed = true
		}
		if job.State == "completed" {
			record := ms.files[job.OutputFile]
			if record == nil || record.Owner != job.Owner {
				job.State = "unknown"
				job.ErrorCode = "media_file_missing"
				job.Progress = 99
				changed = true
			} else if _, err := ms.filePath(record); err != nil {
				job.State = "unknown"
				job.ErrorCode = "media_file_missing"
				job.Progress = 99
				changed = true
			}
		}
		if changed && ms.persistJob(&job) != nil {
			return errors.New("video task state could not be recovered")
		}
		ms.jobs[id] = &job
		if job.Idempotency != "" {
			ms.idempotency[job.Idempotency] = id
		}
	}
	return nil
}

func videoObject(job videoJob) map[string]any {
	status := job.State
	if status == "running" {
		status = "in_progress"
	}
	value := map[string]any{"id": job.ID, "object": "video", "model": job.Model, "status": status, "state": job.State, "progress": job.Progress, "created_at": job.CreatedAt}
	if job.CompletedAt != 0 {
		value["completed_at"] = job.CompletedAt
	}
	if job.ErrorCode != "" {
		message := "The task did not complete with an available video. Do not automatically replay an unknown task."
		if job.ErrorCode == "upstream_auth_required" {
			message = upstreamMediaAuthMessage
		}
		if job.ErrorCode == "media_type_mismatch" {
			message = mediaTypeMismatchMessage
		}
		value["error"] = map[string]string{"code": job.ErrorCode, "message": message}
	}
	if job.ErrorCode == "media_type_mismatch" && job.OutputFile != "" {
		value["output_contract"] = "mismatched"
		item := map[string]any{"file_id": job.OutputFile, "url": "/v1/files/" + job.OutputFile + "/content"}
		if kind := observedKindCategory([]muse.Media{{Mime: job.ObservedMime}}); kind != "" {
			item["kind"] = kind
			item["mime"] = job.ObservedMime
		}
		value["observed_media"] = []map[string]any{item}
	}
	if job.State == "completed" {
		value["download_url"] = "/v1/videos/" + job.ID + "/content"
		value["file_id"] = job.OutputFile
		addMediaMetadata(value, job.Width, job.Height, job.Seconds)
	}
	return value
}

func (ms *mediaService) existingJobLocked(owner, key, fingerprint string) (*videoJob, error) {
	if key == "" {
		return nil, nil
	}
	id := ms.idempotency[key]
	if id == "" {
		return nil, nil
	}
	job := ms.jobs[id]
	if job == nil || job.Owner != owner {
		return nil, errors.New("video task store is inconsistent")
	}
	if job.Fingerprint != fingerprint {
		return nil, &mediaInputError{409, "idempotency_conflict"}
	}
	copy := *job
	return &copy, nil
}

func (ms *mediaService) createVideo(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	input, err := parseMediaInput(w, r, "video")
	if err != nil {
		mediaError(w, err)
		return
	}
	owner, fingerprint := ownerHash(r), mediaFingerprint(input)
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 256 || strings.ContainsAny(key, "\r\n") {
		mediaError(w, inputError("invalid_idempotency_key"))
		return
	}
	if key != "" {
		key = idempotencyHash(owner, key)
	}
	ms.mu.Lock()
	existing, err := ms.existingJobLocked(owner, key, fingerprint)
	ms.mu.Unlock()
	if err != nil {
		mediaError(w, err)
		return
	}
	if existing != nil {
		writeJSON(w, 200, videoObject(*existing))
		return
	}
	refs, err := ms.resolveReferences(r.Context(), owner, input.Refs)
	if err != nil {
		mediaError(w, err)
		return
	}
	ms.mu.Lock()
	existing, err = ms.existingJobLocked(owner, key, fingerprint)
	if err != nil {
		ms.mu.Unlock()
		mediaError(w, err)
		return
	}
	if existing != nil {
		ms.mu.Unlock()
		writeJSON(w, 200, videoObject(*existing))
		return
	}
	account, err := ms.gateway.acquireMedia()
	if err != nil {
		ms.mu.Unlock()
		mediaError(w, err)
		return
	}
	if ms.gateway.creativeHasKey(owner, r.Header.Get("Idempotency-Key")) {
		ms.mu.Unlock()
		ms.gateway.releaseMedia()
		writeError(w, 409, "bound_operation_requires_context", "Query the original creative turn; no generation was submitted.")
		return
	}
	job := &videoJob{ID: "video-" + randomID(), Owner: owner, Model: "muse-video", State: "queued", CreatedAt: time.Now().Unix(), Fingerprint: fingerprint, Idempotency: key}
	if err = ms.persistJob(job); err != nil {
		ms.mu.Unlock()
		ms.gateway.releaseMedia()
		writeError(w, 500, "media_store_error", "The video task could not be saved; no generation was submitted.")
		return
	}
	ms.jobs[job.ID] = job
	if key != "" {
		ms.idempotency[key] = job.ID
	}
	response := videoObject(*job)
	ms.mu.Unlock()
	go ms.runVideo(job.ID, account, input, refs)
	writeJSON(w, 202, response)
}

func (ms *mediaService) runVideo(id string, account *muse.Account, input mediaInput, refs []muse.RefImage) {
	defer ms.gateway.releaseMedia()
	ms.mu.Lock()
	job := ms.jobs[id]
	job.State = "running"
	job.Progress = 1
	if ms.persistJob(job) != nil {
		job.State = "unknown"
		job.ErrorCode = "media_store_error"
		ms.mu.Unlock()
		return
	}
	owner := job.Owner
	ms.mu.Unlock()
	ctx, cancel := context.WithTimeout(ms.gateway.ctx, 12*time.Minute)
	defer cancel()
	requestStarted := time.Now()
	outputs, err := ms.generator.Generate(ctx, account, muse.GenRequest{Kind: "video", Prompt: mediaIntentPrompt(input.Prompt, "video", 1, len(refs)), Refs: refs, N: 1, Timeout: 10 * time.Minute, OnProgress: func(percent int) {
		if percent >= 100 {
			percent = 99
		}
		if percent < 1 {
			percent = 1
		}
		ms.mu.Lock()
		defer ms.mu.Unlock()
		job := ms.jobs[id]
		if job.State == "running" && percent > job.Progress {
			job.Progress = percent
			_ = ms.persistJob(job)
		}
	}})
	outputs, err = absorbMediaTypeMismatch(outputs, err)
	if err != nil {
		logGatewayFailure("video_generate", time.Since(requestStarted), err)
		ms.gateway.mediaAuthError(err)
		_, code, _ := classifyError(err)
		state := "failed"
		var noRetry *muse.NoRetry
		if errors.As(err, &noRetry) || ctx.Err() != nil {
			state = "unknown"
		}
		ms.mu.Lock()
		job := ms.jobs[id]
		job.State = state
		job.ErrorCode = code
		job.CompletedAt = time.Now().Unix()
		_ = ms.persistJob(job)
		ms.mu.Unlock()
		return
	}
	chosen, mismatch := selectContractMedia("video", outputs)
	if mismatch {
		chosen = limitMedia(chosen, 1)
	}
	var record *storedMediaFile
	for _, output := range chosen {
		record, err = ms.registerOutput(owner, output)
		if err == nil {
			break
		}
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	job = ms.jobs[id]
	job.CompletedAt = time.Now().Unix()
	if record == nil {
		job.State = "unknown"
		job.ErrorCode = "media_output_unavailable"
		_ = ms.persistJob(job)
		return
	}
	if mismatch {
		job.State = "failed"
		job.ErrorCode = "media_type_mismatch"
		job.OutputFile = record.ID
		job.ObservedMime = record.Mime
		job.Width, job.Height, job.Seconds = record.Width, record.Height, record.Seconds
		_ = ms.persistJob(job)
		return
	}
	job.State = "completed"
	job.Progress = 100
	job.OutputFile = record.ID
	job.Width, job.Height, job.Seconds = record.Width, record.Height, record.Seconds
	if ms.persistJob(job) != nil {
		job.State = "unknown"
		job.Progress = 99
		job.ErrorCode = "media_store_error"
	}
}

func (ms *mediaService) videoResource(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/videos/"), "/")
	if len(parts) < 1 || len(parts) > 2 || !videoIDPattern.MatchString(parts[0]) || (len(parts) == 2 && parts[1] != "content") {
		writeError(w, 404, "not_found", "Video task not found.")
		return
	}
	ms.mu.Lock()
	job := ms.jobs[parts[0]]
	if job == nil || job.Owner != ownerHash(r) {
		ms.mu.Unlock()
		writeError(w, 404, "not_found", "Video task not found.")
		return
	}
	copy := *job
	ms.mu.Unlock()
	if len(parts) == 1 {
		writeJSON(w, 200, videoObject(copy))
		return
	}
	if copy.State != "completed" {
		writeError(w, 409, "video_not_ready", "Video content is not ready; query the existing task instead of creating another one.")
		return
	}
	record := ms.getFile(copy.OutputFile, copy.Owner)
	if record == nil {
		writeError(w, 404, "media_file_missing", "Video content is unavailable.")
		return
	}
	ms.serveFile(w, r, record)
}
