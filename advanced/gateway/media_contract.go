package main

import (
	"errors"
	"strings"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

const mediaTypeMismatchMessage = "The upstream turn finished with a different media type than this operation requested. Alternate files are listed separately and are not the requested output. Do not replay this request ID."

// absorbMediaTypeMismatch turns a settled wrong-kind SDK result into the
// observed files. An empty observation stays an error so the caller does not
// invent a completed artifact.
func absorbMediaTypeMismatch(outputs []muse.Media, err error) ([]muse.Media, error) {
	var mismatch *muse.MediaTypeMismatch
	if !errors.As(err, &mismatch) {
		return outputs, err
	}
	if len(mismatch.Observed) == 0 {
		return outputs, &muse.NoRetry{Err: errors.New("upstream media type mismatch had no retrievable file")}
	}
	return append([]muse.Media(nil), mismatch.Observed...), nil
}

// selectContractMedia keeps every requested-kind file when any exist. Only a
// settled result with no requested-kind file and at least one other image or
// video is a typed mismatch. Callers apply their own count limit.
func selectContractMedia(kind string, outputs []muse.Media) (chosen []muse.Media, mismatch bool) {
	var matched, other []muse.Media
	for _, output := range outputs {
		switch {
		case strings.HasPrefix(output.Mime, kind+"/"):
			matched = append(matched, output)
		case strings.HasPrefix(output.Mime, "image/"), strings.HasPrefix(output.Mime, "video/"):
			other = append(other, output)
		}
	}
	if len(matched) == 0 && len(other) > 0 {
		return other, true
	}
	return matched, false
}

func limitMedia(items []muse.Media, limit int) []muse.Media {
	if limit > 0 && len(items) > limit {
		return items[len(items)-limit:]
	}
	return items
}

func observedKindCategory(outputs []muse.Media) string {
	image, video := false, false
	for _, output := range outputs {
		if strings.HasPrefix(output.Mime, "image/") {
			image = true
		}
		if strings.HasPrefix(output.Mime, "video/") {
			video = true
		}
	}
	switch {
	case image && video:
		return "image_and_video"
	case video:
		return "video"
	case image:
		return "image"
	default:
		return ""
	}
}

// adapterProgressStage names the SDK's local progress markers. 35 means text
// was seen and the requested media type was not; it is not a render percent.
func adapterProgressStage(percent int) string {
	switch percent {
	case 0:
		return "not_started"
	case 10:
		return "started"
	case 20:
		return "accepted"
	case 35:
		return "text_without_requested_media"
	case 70:
		return "requested_media_seen"
	case 80:
		return "downloading"
	case 100:
		return "stored"
	default:
		return "adapter_stage"
	}
}

func creativeOutputContract(op *creativeTurn) string {
	if op == nil {
		return "unconfirmed"
	}
	switch op.State {
	case "reserved", "running":
		return "pending"
	case "completed":
		return "matched"
	case "failed":
		if op.ErrorCode == "media_type_mismatch" {
			return "mismatched"
		}
		return "failed"
	default:
		return "unconfirmed"
	}
}

func creativeErrorMessage(code, fallback string) string {
	if code == "media_type_mismatch" {
		return mediaTypeMismatchMessage
	}
	return fallback
}
