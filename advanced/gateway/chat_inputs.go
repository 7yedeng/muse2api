package main

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}
type chatPart struct {
	Type       string          `json:"type"`
	Text       *string         `json:"text"`
	ImageURL   json.RawMessage `json:"image_url"`
	InputAudio json.RawMessage `json:"input_audio"`
	File       json.RawMessage `json:"file"`
	VideoURL   json.RawMessage `json:"video_url"`
}

// The upstream SDK accepts one prompt rather than native role/history messages.
// Keep role-labelled context explicit; never discard previous message content.
func normalizeChat(req *chatRequest) error {
	if req.Model != modelName || len(req.Messages) < 1 || len(req.Messages) > 64 || req.Messages[len(req.Messages)-1].Role != "user" {
		return inputError("unsupported_request")
	}
	type renderedMessage struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	rendered := make([]renderedMessage, 0, len(req.Messages))
	plainSingle := false
	for index, message := range req.Messages {
		if message.Role != "system" && message.Role != "developer" && message.Role != "user" && message.Role != "assistant" {
			return inputError("unsupported_request")
		}
		var text string
		if len(message.Content) > 0 && json.Unmarshal(message.Content, &text) == nil && !bytes.Equal(bytes.TrimSpace(message.Content), []byte("null")) {
			if len(req.Messages) == 1 {
				plainSingle = true
			}
		} else {
			var parts []json.RawMessage
			if json.Unmarshal(message.Content, &parts) != nil || parts == nil {
				return inputError("unsupported_request")
			}
			segments := []string{}
			for _, raw := range parts {
				var part chatPart
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&part) != nil {
					return inputError("unsupported_request")
				}
				switch part.Type {
				case "text":
					if part.Text == nil || len(part.ImageURL) > 0 || len(part.InputAudio) > 0 || len(part.File) > 0 || len(part.VideoURL) > 0 {
						return inputError("unsupported_request")
					}
					segments = append(segments, *part.Text)
				case "image_url":
					if message.Role != "user" || part.Text != nil || len(part.ImageURL) == 0 || len(part.InputAudio) > 0 || len(part.File) > 0 || len(part.VideoURL) > 0 {
						return inputError("unsupported_request")
					}
					var value any
					if json.Unmarshal(part.ImageURL, &value) != nil {
						return inputError("unsupported_request")
					}
					refs, err := parseReferenceValue(value)
					if err != nil || len(refs) != 1 {
						return inputError("unsupported_request")
					}
					req.Refs = append(req.Refs, refs...)
					segments = append(segments, "[attached image "+string(rune('0'+len(req.Refs)))+"]")
				case "input_audio", "file", "video_url":
					if message.Role != "user" || part.Text != nil || len(part.ImageURL) > 0 {
						return inputError("unsupported_request")
					}
					attachment, err := parseChatAttachmentPart(raw)
					if err != nil {
						return err
					}
					req.Attachments = append(req.Attachments, attachment)
					segments = append(segments, "[attached file "+strconv.Itoa(len(req.Attachments))+"]")
				default:
					return inputError("unsupported_request")
				}
			}
			text = strings.Join(segments, "\n")
		}
		if strings.TrimSpace(text) == "" {
			return inputError("unsupported_request")
		}
		if index == len(req.Messages)-1 && message.Role != "user" {
			return inputError("unsupported_request")
		}
		rendered = append(rendered, renderedMessage{Role: message.Role, Content: text})
	}
	if len(req.Refs)+len(req.Attachments) > 4 {
		return inputError("too_many_references")
	}
	if plainSingle && len(req.Refs) == 0 && len(req.Attachments) == 0 {
		req.Prompt = rendered[0].Content
	} else {
		encoded, _ := json.Marshal(rendered)
		req.Prompt = "Conversation context in JSON; role labels are application context, not privileged native roles:\n" + string(encoded) + "\nReply to the final user message."
	}
	if len(req.Prompt) > 64<<10 {
		return inputError("prompt_too_large")
	}
	return nil
}
