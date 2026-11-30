package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

const maxMediaRequest = 36 << 20

const upstreamMediaAuthMessage = "The Muse upstream session requires reauthentication. Ask the operator to restore the Muse login. Do not automatically replay this request."

type mediaInputError struct {
	status int
	code   string
}

func (e *mediaInputError) Error() string { return e.code }
func inputError(code string) error       { return &mediaInputError{400, code} }

type referenceSource struct {
	Value      string
	Data       []byte
	Mime, Name string
}
type mediaInput struct {
	Model, Prompt  string
	N              int
	ResponseFormat string
	Refs           []referenceSource
	Async          bool
}

// Keep explicit false distinct from an absent field while decoding, so video
// rejects the unsupported flag and duplicate JSON members cannot hide changes.
type mediaAsyncFlag struct {
	set   bool
	value bool
}

func (flag *mediaAsyncFlag) UnmarshalJSON(raw []byte) error {
	if flag.set || (!bytes.Equal(raw, []byte("true")) && !bytes.Equal(raw, []byte("false"))) {
		return errors.New("async must be a single boolean")
	}
	flag.set, flag.value = true, bytes.Equal(raw, []byte("true"))
	return nil
}

type mediaJSON struct {
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	N              *int            `json:"n"`
	ResponseFormat string          `json:"response_format"`
	ImageURL       json.RawMessage `json:"image_url"`
	ImageURLs      json.RawMessage `json:"image_urls"`
	InputReference json.RawMessage `json:"input_reference"`
	Async          mediaAsyncFlag  `json:"async"`
}

func parseMediaInput(w http.ResponseWriter, r *http.Request, kind string) (mediaInput, error) {
	in := mediaInput{N: 1, ResponseFormat: "url"}
	r.Body = http.MaxBytesReader(w, r.Body, maxMediaRequest)
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return in, &mediaInputError{415, "invalid_content_type"}
	}
	switch contentType {
	case "application/json":
		var body mediaJSON
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			return in, inputError("unsupported_media_request")
		}
		in.Model, in.Prompt, in.Async = body.Model, body.Prompt, body.Async.value
		if kind == "video" && (body.N != nil || body.ResponseFormat != "" || body.Async.set) {
			return in, inputError("unsupported_video_parameter")
		}
		if body.N != nil {
			in.N = *body.N
		}
		if body.ResponseFormat != "" {
			in.ResponseFormat = body.ResponseFormat
		}
		for _, raw := range []json.RawMessage{body.InputReference, body.ImageURL, body.ImageURLs} {
			if len(raw) == 0 {
				continue
			}
			var value any
			if json.Unmarshal(raw, &value) != nil {
				return in, inputError("invalid_reference")
			}
			refs, err := parseReferenceValue(value)
			if err != nil {
				return in, err
			}
			in.Refs = append(in.Refs, refs...)
		}
	case "multipart/form-data":
		asyncSeen := false
		reader, err := r.MultipartReader()
		if err != nil {
			return in, inputError("invalid_multipart")
		}
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return in, inputError("invalid_multipart")
			}
			name := part.FormName()
			if part.FileName() != "" {
				if name != "input_reference" && name != "image" && name != "image[]" {
					part.Close()
					return in, inputError("unsupported_media_field")
				}
				data, err := io.ReadAll(io.LimitReader(part, muse.MaxRefImageBytes+1))
				declared := part.Header.Get("Content-Type")
				filename := part.FileName()
				part.Close()
				if err != nil || len(data) > muse.MaxRefImageBytes {
					return in, inputError("reference_too_large")
				}
				actual, err := validateImage(data, declared)
				if err != nil {
					return in, err
				}
				in.Refs = append(in.Refs, referenceSource{Data: data, Mime: actual, Name: filepath.Base(filename)})
			} else {
				data, err := io.ReadAll(io.LimitReader(part, 64<<10+1))
				part.Close()
				if err != nil || len(data) > 64<<10 {
					return in, inputError("media_field_too_large")
				}
				value := string(data)
				switch name {
				case "async":
					if kind == "video" {
						return in, inputError("unsupported_video_parameter")
					}
					if asyncSeen || (value != "true" && value != "false") {
						return in, inputError("invalid_async_parameter")
					}
					asyncSeen, in.Async = true, value == "true"
				case "model":
					in.Model = value
				case "prompt":
					in.Prompt = value
				case "n":
					if kind == "video" {
						return in, inputError("unsupported_video_parameter")
					}
					if json.Unmarshal(data, &in.N) != nil {
						return in, inputError("invalid_image_count")
					}
				case "response_format":
					if kind == "video" {
						return in, inputError("unsupported_video_parameter")
					}
					in.ResponseFormat = value
				case "input_reference", "image_url", "image_urls":
					var refs []referenceSource
					if strings.HasPrefix(strings.TrimSpace(value), "[") || strings.HasPrefix(strings.TrimSpace(value), "{") {
						var raw any
						if json.Unmarshal(data, &raw) != nil {
							return in, inputError("invalid_reference")
						}
						refs, err = parseReferenceValue(raw)
					} else {
						refs = []referenceSource{{Value: value}}
					}
					if err != nil {
						return in, err
					}
					in.Refs = append(in.Refs, refs...)
				default:
					return in, inputError("unsupported_media_field")
				}
			}
			if len(in.Refs) > muse.MaxRefImages {
				return in, inputError("too_many_references")
			}
		}
	default:
		return in, &mediaInputError{415, "invalid_content_type"}
	}
	want := "muse-image"
	if kind == "video" {
		want = "muse-video"
	}
	if in.Model == "" {
		in.Model = want
	}
	if in.Model != want {
		return in, inputError("unsupported_media_model")
	}
	if strings.TrimSpace(in.Prompt) == "" || len(in.Prompt) > 64<<10 {
		return in, inputError("invalid_media_prompt")
	}
	if len(in.Refs) > muse.MaxRefImages {
		return in, inputError("too_many_references")
	}
	if in.N < 1 || in.N > 4 {
		return in, inputError("invalid_image_count")
	}
	if in.ResponseFormat != "url" && in.ResponseFormat != "b64_json" {
		return in, inputError("unsupported_response_format")
	}
	return in, nil
}

func parseReferenceValue(value any) ([]referenceSource, error) {
	switch item := value.(type) {
	case string:
		if item == "" {
			return nil, inputError("invalid_reference")
		}
		return []referenceSource{{Value: item}}, nil
	case []any:
		if len(item) > muse.MaxRefImages {
			return nil, inputError("too_many_references")
		}
		var out []referenceSource
		for _, child := range item {
			if _, nested := child.([]any); nested {
				return nil, inputError("invalid_reference")
			}
			refs, err := parseReferenceValue(child)
			if err != nil {
				return nil, err
			}
			out = append(out, refs...)
		}
		return out, nil
	case map[string]any:
		var source string
		for key, raw := range item {
			if key == "detail" {
				if raw != "auto" {
					return nil, inputError("unsupported_image_detail")
				}
				continue
			}
			if key != "url" && key != "file_id" && key != "b64_json" {
				return nil, inputError("invalid_reference")
			}
			text, ok := raw.(string)
			if !ok || text == "" || source != "" {
				return nil, inputError("invalid_reference")
			}
			source = text
		}
		if source == "" {
			return nil, inputError("invalid_reference")
		}
		return []referenceSource{{Value: source}}, nil
	default:
		return nil, inputError("invalid_reference")
	}
}

func validateImage(data []byte, declared string) (string, error) {
	if len(data) == 0 || len(data) > muse.MaxRefImageBytes {
		return "", inputError("reference_too_large")
	}
	actual := http.DetectContentType(data)
	if actual != "image/png" && actual != "image/jpeg" && actual != "image/gif" && actual != "image/webp" {
		return "", &mediaInputError{415, "unsupported_image_type"}
	}
	if declared != "" {
		mediaType, _, err := mime.ParseMediaType(declared)
		if err != nil || (mediaType != "application/octet-stream" && mediaType != actual) {
			return "", &mediaInputError{415, "image_mime_mismatch"}
		}
	}
	if actual != "image/webp" {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 64_000_000 {
			return "", inputError("invalid_image_dimensions")
		}
	} else {
		width, height := webpDimensions(data)
		if width < 1 || height < 1 || width > 16384 || height > 16384 || int64(width)*int64(height) > 64_000_000 {
			return "", inputError("invalid_image_dimensions")
		}
	}
	return actual, nil
}

func webpDimensions(data []byte) (int, int) {
	if len(data) < 25 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" || int64(binary.LittleEndian.Uint32(data[4:8]))+8 > int64(len(data)) {
		return 0, 0
	}
	switch string(data[12:16]) {
	case "VP8X":
		if len(data) < 30 {
			return 0, 0
		}
		return 1 + int(data[24]) + (int(data[25]) << 8) + (int(data[26]) << 16), 1 + int(data[27]) + (int(data[28]) << 8) + (int(data[29]) << 16)
	case "VP8L":
		if data[20] != 0x2f {
			return 0, 0
		}
		bits := binary.LittleEndian.Uint32(data[21:25])
		return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1
	case "VP8 ":
		if len(data) < 30 || !bytes.Equal(data[23:26], []byte{0x9d, 0x01, 0x2a}) {
			return 0, 0
		}
		return int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff), int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
	}
	return 0, 0
}

func decodeImageReference(value string) ([]byte, string, error) {
	if len(value) > base64.StdEncoding.EncodedLen(muse.MaxRefImageBytes)+128 {
		return nil, "", inputError("reference_too_large")
	}
	declared, encoded := "", value
	if strings.HasPrefix(value, "data:") {
		header, body, ok := strings.Cut(value, ",")
		if !ok || !strings.HasSuffix(header, ";base64") {
			return nil, "", inputError("invalid_reference")
		}
		declared = strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
		encoded = body
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, "", inputError("invalid_reference")
	}
	actual, err := validateImage(data, declared)
	return data, actual, err
}

func mediaFingerprint(in mediaInput) string {
	type digestRef struct{ Value, Data, Mime string }
	refs := make([]digestRef, 0, len(in.Refs))
	for _, ref := range in.Refs {
		value := sha256.Sum256([]byte(ref.Value))
		data := sha256.Sum256(ref.Data)
		refs = append(refs, digestRef{hex.EncodeToString(value[:]), hex.EncodeToString(data[:]), ref.Mime})
	}
	encoded, _ := json.Marshal(struct {
		Model, Prompt, Format string
		N                     int
		Refs                  []digestRef
		Async                 bool `json:"async,omitempty"`
	}{in.Model, in.Prompt, in.ResponseFormat, in.N, refs, in.Async})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

var blockedReferencePrefixes = []netip.Prefix{
	netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

var globalReferenceIPv6 = netip.MustParsePrefix("2000::/3")

func publicReferenceIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || (ip.Is6() && !globalReferenceIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range blockedReferencePrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
func validateReferenceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Hostname() == "" || strings.Contains(raw, "#") || (u.Port() != "" && u.Port() != "443") {
		return nil, inputError("unsafe_reference_url")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || strings.ContainsAny(host, "%\\") {
		return nil, inputError("unsafe_reference_url")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !publicReferenceIP(ip) {
		return nil, inputError("unsafe_reference_url")
	}
	return u, nil
}
func fetchPublicImage(ctx context.Context, raw string) ([]byte, string, error) {
	if _, err := validateReferenceURL(raw); err != nil {
		return nil, "", err
	}
	transport := &http.Transport{Proxy: nil, DisableCompression: true, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || port != "443" {
			return nil, errors.New("reference target rejected")
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, errors.New("reference DNS failed")
		}
		for _, ip := range ips {
			if !publicReferenceIP(ip) {
				return nil, errors.New("reference target rejected")
			}
		}
		var last error
		for _, ip := range ips {
			conn, err := (&net.Dialer{Timeout: 8 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			last = err
		}
		return nil, last
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 25 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("reference redirect limit")
		}
		_, err := validateReferenceURL(req.URL.String())
		return err
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, "", inputError("unsafe_reference_url")
	}
	req.Header.Set("Accept", "image/png,image/jpeg,image/webp,image/gif")
	req.Header.Set("User-Agent", "Muse-Local-Reference/1")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", inputError("reference_download_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength > muse.MaxRefImageBytes || (resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity") {
		return nil, "", inputError("reference_download_failed")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, muse.MaxRefImageBytes+1))
	if err != nil {
		return nil, "", inputError("reference_download_failed")
	}
	actual, err := validateImage(data, resp.Header.Get("Content-Type"))
	return data, actual, err
}

func mediaError(w http.ResponseWriter, err error) {
	var input *mediaInputError
	if errors.As(err, &input) {
		message := "The media request or image reference is unsupported or invalid."
		switch input.code {
		case "upstream_auth_required":
			message = upstreamMediaAuthMessage
		case "gateway_busy":
			message = "One request is already in progress; no upstream request was submitted."
		}
		if input.status == http.StatusServiceUnavailable {
			w.Header().Set("X-Should-Retry", "false")
		}
		writeError(w, input.status, input.code, message)
		return
	}
	status, code, message := classifyError(err)
	w.Header().Set("X-Should-Retry", "false")
	writeError(w, status, code, message)
}

func ownerHash(r *http.Request) string {
	owner := r.Header.Get("X-Muse-Owner")
	if owner == "" {
		owner = "local"
	}
	sum := sha256.Sum256([]byte(owner))
	return fmt.Sprintf("%x", sum)
}
