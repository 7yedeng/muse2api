package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A rejected intent has a durable terminal identity too. This receipt lets the
// relay recover after its own write/response failed, without inferring that a
// transient 404 means that a create request could not still be dispatched.
type billingRejection struct {
	Owner     string `json:"owner_hash"`
	TaskID    string `json:"billing_task_id"`
	CreatedAt int64  `json:"created_at"`
}

func billingRejectionObject(receipt *billingRejection) map[string]any {
	return map[string]any{"object": "muse.billing_task", "state": "failed", "dispatch_state": "not_dispatched", "billing_task_id": receipt.TaskID, "created_at": receipt.CreatedAt}
}

func (ms *mediaService) billingRejection(owner, task string) *billingRejection {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if saved := ms.billingRejections[imageBillingKey(owner, task)]; saved != nil {
		copy := *saved
		return &copy
	}
	return nil
}

func (ms *mediaService) saveBillingRejection(owner, task string) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	key := imageBillingKey(owner, task)
	if ms.billingRejections[key] != nil {
		return nil
	}
	receipt := &billingRejection{Owner: owner, TaskID: task, CreatedAt: time.Now().Unix()}
	if err := atomicMediaJSON(filepath.Join(ms.billingReceiptsDir, idempotencyHash(owner, task)+".json"), receipt); err != nil {
		return err
	}
	ms.billingRejections[key] = receipt
	return nil
}

func (ms *mediaService) loadBillingRejections() error {
	entries, err := os.ReadDir(ms.billingReceiptsDir)
	if err != nil {
		return errors.New("billing receipt store is unavailable")
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(ms.billingReceiptsDir, entry.Name()))
		var receipt billingRejection
		if err != nil || json.Unmarshal(data, &receipt) != nil || !creativeOwnerPattern.MatchString(receipt.Owner) || !creativeOwnerPattern.MatchString(receipt.TaskID) || receipt.CreatedAt <= 0 || entry.Name() != idempotencyHash(receipt.Owner, receipt.TaskID)+".json" {
			return errors.New("billing receipt metadata is invalid")
		}
		ms.billingRejections[imageBillingKey(receipt.Owner, receipt.TaskID)] = &receipt
	}
	return nil
}
