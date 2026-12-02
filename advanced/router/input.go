package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

const maxRequest = 96 << 20
const maxJSON = 96 << 20
const maxBinary = 256 << 20

var errInput = errors.New("invalid router request")

type requestInput struct {
	body            []byte
	fingerprint     string
	refs            []string
	projectIdentity map[string]string
}

func parseInput(r *http.Request) (requestInput, error) {
	var in requestInput
	if r.Body != nil {
		var err error
		in.body, err = io.ReadAll(io.LimitReader(r.Body, maxRequest+1))
		if err != nil || len(in.body) > maxRequest {
			return in, errInput
		}
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil && len(in.body) > 0 {
		return in, errInput
	}
	var canonical []byte
	switch {
	case len(in.body) == 0:
	case mediaType == "application/json":
		var raw any
		d := json.NewDecoder(bytes.NewReader(in.body))
		d.UseNumber()
		if d.Decode(&raw) != nil || d.Decode(&struct{}{}) != io.EOF {
			return in, errInput
		}
		canonical, err = json.Marshal(raw)
		if err != nil {
			return in, errInput
		}
		collectInputRefs(raw, "", &in.refs)
		if r.URL.Path == "/v1/muse/conversations" {
			if obj, ok := raw.(map[string]any); ok {
				in.projectIdentity = map[string]string{}
				for _, key := range []string{"client_id", "client_chat_id", "title", "mode", "input_mode"} {
					if value, ok := obj[key].(string); ok {
						in.projectIdentity[key] = value
					}
				}
				if in.projectIdentity["client_id"] == "" || in.projectIdentity["client_chat_id"] == "" || in.projectIdentity["mode"] != "native" || in.projectIdentity["input_mode"] != "delta" {
					return in, errInput
				}
			}
		}
	case mediaType == "multipart/form-data":
		reader := multipart.NewReader(bytes.NewReader(in.body), params["boundary"])
		// Scalar field ordering and random transport boundaries do not matter.
		// Gateway appends references in global wire order across every alias,
		// so preserve that sequence in addition to grouped scalar fields.
		fields := map[string][]any{}
		orderedReferences := []any{}
		for count := 0; ; count++ {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil || count >= 64 {
				return in, errInput
			}
			data, readErr := io.ReadAll(io.LimitReader(part, maxRequest+1))
			part.Close()
			if readErr != nil || len(data) > maxRequest {
				return in, errInput
			}
			name := part.FormName()
			if name == "" {
				return in, errInput
			}
			if part.FileName() != "" {
				value := map[string]string{"filename": part.FileName(), "mime": part.Header.Get("Content-Type"), "sha256": digest(string(data))}
				fields[name] = append(fields[name], value)
				if multipartReferenceField(name) {
					orderedReferences = append(orderedReferences, map[string]any{"field": name, "value": value})
				}
			} else {
				if len(data) > 64<<10 {
					return in, errInput
				}
				value := string(data)
				var decoded any
				if referenceField(name) && json.Unmarshal(data, &decoded) == nil {
					collectInputRefs(decoded, name, &in.refs)
					encoded, _ := json.Marshal(decoded)
					value = string(encoded)
				} else {
					collectInputRefs(value, name, &in.refs)
				}
				fields[name] = append(fields[name], value)
				if multipartReferenceField(name) {
					orderedReferences = append(orderedReferences, map[string]any{"field": name, "value": value})
				}
			}
		}
		canonical, _ = json.Marshal(map[string]any{"fields": fields, "ordered_references": orderedReferences})
	default:
		return in, errInput
	}
	// One namespace across endpoints; a repeated identity with a changed path,
	// project, revision, JSON value or multipart file is a conflict.
	in.fingerprint = digest(r.Method + "\x00" + r.URL.Path + "\x00" + r.Header.Get("X-Muse-Conversation-Id") + "\x00" + r.Header.Get("X-Muse-Expected-Revision") + "\x00" + mediaType + "\x00" + string(canonical))
	sort.Strings(in.refs)
	return in, nil
}
func referenceField(key string) bool {
	switch key {
	case "file_id", "image_url", "image_urls", "input_reference", "url", "file", "input_audio", "file_url", "video_url", "file_data", "data", "b64_json":
		return true
	}
	return false
}

func multipartReferenceField(key string) bool {
	switch key {
	case "image", "image[]", "input_reference", "image_url", "image_urls":
		return true
	}
	return false
}
func collectInputRefs(raw any, key string, refs *[]string) {
	switch v := raw.(type) {
	case map[string]any:
		for k, child := range v {
			collectInputRefs(child, k, refs)
		}
	case []any:
		for _, child := range v {
			collectInputRefs(child, key, refs)
		}
	case string:
		if !referenceField(key) {
			return
		}
		if resourcePattern.MatchString(v) {
			*refs = append(*refs, v)
			return
		}
		// Any relative API reference, including a fully qualified gateway URL,
		// must be checked against this router's immutable ownership map.
		u, err := url.Parse(v)
		if err == nil && strings.HasPrefix(u.Path, "/v1/") {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(parts) >= 3 && (parts[1] == "files" || parts[1] == "videos") {
				*refs = append(*refs, parts[2])
			}
		}
	}
}
