package main

import (
	"bytes"
	"log/slog"
	"testing"
)

func TestSafeLogAllowsOnlyFiveBoundedColdAttempts(t *testing.T) {
	for _, attempt := range []int{0, 1, 2, 3, 4, 5, 6, 999} {
		var out bytes.Buffer
		slog.New(newSafeSDKHandler(&out)).Warn("连接 hatch 网关失败", "attempt", attempt, "token", "private-token-do-not-export")
		entry := readSafeLog(t, out.Bytes())
		value, present := entry["attempt"]
		if attempt >= 1 && attempt <= 5 {
			if !present || value != float64(attempt) {
				t.Fatal("bounded handshake attempt lost")
			}
		} else if present {
			t.Fatal("out-of-bounds attempt logged")
		}
		if bytes.Contains(out.Bytes(), []byte("private-token-do-not-export")) {
			t.Fatal("unrelated secret attribute escaped")
		}
	}
}
