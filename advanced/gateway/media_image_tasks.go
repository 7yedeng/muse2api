package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Only relay-associated legacy images need this ledger. Existing unassociated
// synchronous calls keep their original request/response and fingerprint.
type imageJob struct {
	ID            string   `json:"id"`
	Owner         string   `json:"owner_hash"`
	BillingTaskID string   `json:"billing_task_id"`
	Fingerprint   string   `json:"fingerprint"`
	Idempotency   string   `json:"idempotency_hash,omitempty"`
	State         string   `json:"state"`
	CreatedAt     int64    `json:"created_at"`
	OutputFiles   []string `json:"output_files,omitempty"`
}

var imageJobPattern = regexp.MustCompile(`^image-[0-9a-f]{48}$`)

func imageBillingKey(owner, id string) string { return owner + "\x00" + id }

func (ms *mediaService) persistImageJob(job *imageJob) error {
	return atomicMediaJSON(filepath.Join(ms.imageTasksDir, job.ID+".json"), job)
}

func (ms *mediaService) loadImageJobs() error {
	entries, err := os.ReadDir(ms.imageTasksDir)
	if err != nil {
		return errors.New("image task store is unavailable")
	}
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || !imageJobPattern.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(ms.imageTasksDir, entry.Name()))
		var job imageJob
		if err != nil || json.Unmarshal(data, &job) != nil || job.ID != id || job.Owner == "" || !creativeOwnerPattern.MatchString(job.BillingTaskID) || job.Fingerprint == "" || job.CreatedAt <= 0 || len(job.OutputFiles) > 4 {
			return errors.New("image task metadata is invalid")
		}
		if job.State != "running" && job.State != "unknown" && job.State != "failed" && job.State != "completed" {
			return errors.New("image task state is invalid")
		}
		changed := false
		if job.State == "running" {
			job.State, changed = "unknown", true
		}
		for _, id := range job.OutputFiles {
			record := ms.files[id]
			if record == nil || record.Owner != job.Owner || record.BillingTaskID != job.BillingTaskID {
				job.State, changed = "unknown", true
			}
		}
		if job.State == "completed" && len(job.OutputFiles) == 0 {
			return errors.New("image task output is invalid")
		}
		key := imageBillingKey(job.Owner, job.BillingTaskID)
		if ms.imageJobs[key] != nil {
			return errors.New("image task association is duplicated")
		}
		if changed && ms.persistImageJob(&job) != nil {
			return errors.New("image task recovery could not be saved")
		}
		ms.imageJobs[key] = &job
	}
	return nil
}

func (ms *mediaService) beginImageJob(owner, task, fingerprint, key string) (*imageJob, bool, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if key != "" {
		key = idempotencyHash(owner, key)
	}
	for _, job := range ms.imageJobs {
		if job.Owner != owner || job.BillingTaskID != task && (key == "" || job.Idempotency != key) {
			continue
		}
		if job.BillingTaskID != task || job.Fingerprint != fingerprint || job.Idempotency != key {
			return nil, false, &mediaInputError{409, "idempotency_conflict"}
		}
		copy := *job
		return &copy, false, nil
	}
	job := &imageJob{ID: "image-" + randomID(), Owner: owner, BillingTaskID: task, Fingerprint: fingerprint, Idempotency: key, State: "running", CreatedAt: time.Now().Unix()}
	// The association and execution intent are one atomic write before Generate.
	if ms.persistImageJob(job) != nil {
		return nil, false, &mediaInputError{500, "media_store_error"}
	}
	ms.imageJobs[imageBillingKey(owner, task)] = job
	copy := *job
	return &copy, true, nil
}

func (ms *mediaService) finishImageJob(original *imageJob, state string, ids []string) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	key := imageBillingKey(original.Owner, original.BillingTaskID)
	job := ms.imageJobs[key]
	if job == nil || job.ID != original.ID {
		return errors.New("original image task is missing")
	}
	copy := *job
	copy.State, copy.OutputFiles = state, append([]string(nil), ids...)
	if err := ms.persistImageJob(&copy); err != nil {
		return err
	}
	ms.imageJobs[key] = &copy
	return nil
}

func (ms *mediaService) imageJobResult(job *imageJob, format string) (map[string]any, error) {
	data := []any{}
	for _, id := range job.OutputFiles {
		record := ms.getFile(id, job.Owner)
		if record == nil || record.BillingTaskID != job.BillingTaskID {
			return nil, errors.New("original image output is unavailable")
		}
		item := map[string]any{"file_id": id}
		addBillingTask(item, job.BillingTaskID)
		if format == "b64_json" {
			path, err := ms.filePath(record)
			if err != nil {
				return nil, err
			}
			raw, err := os.ReadFile(path)
			if err != nil || len(raw) > 64<<20 {
				return nil, errors.New("original image output is unavailable")
			}
			item["b64_json"] = base64.StdEncoding.EncodeToString(raw)
		} else {
			item["url"] = "/v1/files/" + id + "/content"
		}
		data = append(data, item)
	}
	out := map[string]any{"created": job.CreatedAt, "data": data}
	addBillingTask(out, job.BillingTaskID)
	return out, nil
}

func (ms *mediaService) imageJobObject(job *imageJob) map[string]any {
	out := map[string]any{"id": job.ID, "object": "muse.image_task", "state": job.State, "created_at": job.CreatedAt, "billing_task_id": job.BillingTaskID}
	if job.State == "completed" {
		if result, err := ms.imageJobResult(job, "url"); err == nil {
			out["result"] = result
		} else {
			out["state"] = "unknown"
		}
	}
	return out
}
