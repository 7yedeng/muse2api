package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

func TestCreativeVideoAndTurnExposeSelectedFileMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		seconds  float64
		multiple bool
	}{
		{name: "fractional duration", seconds: 3.25},
		{name: "missing duration"},
		{name: "last matching output", seconds: 7.125, multiple: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, client, _ := newCreativeFixture(t)
			client.generate = func(ctx context.Context, _ muse.GenRequest) ([]muse.Media, error) {
				if err := muse.TurnOptionsFromContext(ctx).OnAccepted("video-metadata-ack"); err != nil {
					return nil, err
				}
				// Synthetic container metadata exercises routing and measurement;
				// this is not a playable-video or decode validation fixture.
				if err := os.WriteFile(filepath.Join(g.media.mediaDir, "selected.mp4"), mp4MetadataFixture(1280, 720, tc.seconds), 0600); err != nil {
					return nil, err
				}
				outputs := []muse.Media{}
				if tc.multiple {
					outputs = append(outputs, muse.Media{Filename: "preview.mp4", Kind: "video", Mime: "video/mp4", Width: 320, Height: 180, Seconds: 1})
				}
				outputs = append(outputs, muse.Media{Filename: "selected.mp4", Kind: "video", Mime: "video/mp4", Width: 1280, Height: 720, Seconds: tc.seconds})
				if tc.multiple {
					outputs = append(outputs, muse.Media{Filename: "poster.png", Kind: "image", Mime: "image/png", Width: 640, Height: 360})
				}
				return outputs, nil
			}
			cid := createCreativeProject(t, g, creativeOwnerA, "create-metadata-project", "metadata-project")
			created := creativeJSON(t, creativeRequest(g, "POST", "/v1/videos", creativeOwnerA, "create-metadata-video", cid, 0, map[string]any{"model": "muse-video", "prompt": "animate a geometric shape"}), 202)
			videoID := created["id"].(string)
			turnID := created["muse"].(map[string]any)["turn_id"].(string)
			var video map[string]any
			deadline := time.Now().Add(3 * time.Second)
			for {
				video = creativeJSON(t, creativeRequest(g, "GET", "/v1/videos/"+videoID, creativeOwnerA, "", "", 0, nil), 200)
				if video["status"] == "completed" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("video failed to complete: %v", video)
				}
				time.Sleep(time.Millisecond)
			}
			turn := creativeJSON(t, creativeRequest(g, "GET", "/v1/muse/turns/"+turnID, creativeOwnerA, "", "", 0, nil), 200)
			file := creativeJSON(t, creativeRequest(g, "GET", "/v1/files/"+video["file_id"].(string), creativeOwnerA, "", "", 0, nil), 200)
			for _, value := range []map[string]any{video, turn["result"].(map[string]any), file} {
				if value["width"] != float64(1280) || value["height"] != float64(720) {
					t.Fatalf("selected file dimensions were lost or replaced: %v", value)
				}
				if tc.seconds == 0 {
					if _, exists := value["seconds"]; exists {
						t.Fatalf("unknown duration was invented: %v", value)
					}
				} else if value["seconds"] != tc.seconds {
					t.Fatalf("fractional duration was lost: %v", value)
				}
			}
			if file["filename"] != "selected.mp4" || client.generateCalls.Load() != 1 {
				t.Fatal("metadata selected an earlier output or caused a replay")
			}
		})
	}
}
