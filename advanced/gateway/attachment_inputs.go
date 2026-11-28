package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

const maxAttachments = 4
const maxAttachmentBytes = 1 << 20
const maxAttachmentTotalBytes = 24 << 20

// These are local input-normalisation types, not an upstream wire schema.
// Nothing in this file submits a model turn or makes an attachment visible to it.
type attachmentSource struct {
	Value, Mime, Name, Kind string
	Data                    []byte
}
type validatedAttachment struct {
	Data       []byte
	Mime, Name string
}
type attachmentFetcher func(context.Context, string) ([]byte, string, error)

func attachmentMIME(value string) string {
	switch value {
	case "application/pdf", "video/mp4":
		return value
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		return "audio/wav"
	case "audio/mpeg", "audio/mp3":
		return "audio/mpeg"
	}
	return ""
}

func validateAttachmentData(data []byte, declared string) (string, error) {
	if len(data) == 0 || len(data) > maxAttachmentBytes {
		return "", inputError("attachment_too_large")
	}
	actual := ""
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")) && validAttachmentPDF(data):
		actual = "application/pdf"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" && validAttachmentWAV(data):
		actual = "audio/wav"
	case validAttachmentMP3(data):
		actual = "audio/mpeg"
	case validAttachmentMP4(data):
		actual = "video/mp4"
	}
	if actual == "" {
		return "", &mediaInputError{415, "invalid_attachment_container"}
	}
	if declared != "" {
		value, _, err := mime.ParseMediaType(declared)
		if err != nil || (value != "application/octet-stream" && attachmentMIME(value) != actual) {
			return "", &mediaInputError{415, "attachment_mime_mismatch"}
		}
	}
	return actual, nil
}

// Container checks reject wrong/truncated formats; they do not execute PDF code,
// decode codecs, transcribe audio, extract frames, or claim model understanding.
func validAttachmentPDF(data []byte) bool {
	if len(data) < 24 || data[6] != '.' || !((data[5] == '1' && data[7] >= '0' && data[7] <= '7') || (data[5] == '2' && data[7] == '0')) {
		return false
	}
	end := bytes.TrimSpace(data)
	if !bytes.HasSuffix(end, []byte("%%EOF")) || !bytes.Contains(data, []byte(" obj")) {
		return false
	}
	index := bytes.LastIndex(end, []byte("startxref"))
	if index < 0 {
		return false
	}
	fields := bytes.Fields(end[index+len("startxref"):])
	if len(fields) != 2 || string(fields[1]) != "%%EOF" {
		return false
	}
	offset, err := strconv.ParseUint(string(fields[0]), 10, 64)
	return err == nil && offset > 0 && offset < uint64(index)
}

func validAttachmentWAV(data []byte) bool {
	if len(data) < 44 || uint64(binary.LittleEndian.Uint32(data[4:8]))+8 != uint64(len(data)) {
		return false
	}
	fmtFound, dataFound := false, false
	var alignment uint16
	for offset := 12; offset < len(data); {
		if len(data)-offset < 8 {
			return false
		}
		size := uint64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		start := offset + 8
		if size > uint64(len(data)-start) {
			return false
		}
		chunk := data[start : start+int(size)]
		switch string(data[offset : offset+4]) {
		case "fmt ":
			if fmtFound || len(chunk) < 16 {
				return false
			}
			format, channels := binary.LittleEndian.Uint16(chunk), binary.LittleEndian.Uint16(chunk[2:])
			rate, byteRate := binary.LittleEndian.Uint32(chunk[4:]), binary.LittleEndian.Uint32(chunk[8:])
			alignment = binary.LittleEndian.Uint16(chunk[12:])
			bits := binary.LittleEndian.Uint16(chunk[14:])
			if (format != 1 && format != 3) || channels < 1 || channels > 8 || rate == 0 || rate > 384000 || bits == 0 || bits > 64 || bits%8 != 0 || alignment != channels*(bits/8) || uint64(byteRate) != uint64(rate)*uint64(alignment) {
				return false
			}
			fmtFound = true
		case "data":
			if !fmtFound || dataFound || size == 0 || size%uint64(alignment) != 0 {
				return false
			}
			dataFound = true
		}
		next := uint64(start) + size + size%2
		if next > uint64(len(data)) {
			return false
		}
		offset = int(next)
	}
	return fmtFound && dataFound
}

func attachmentMP3FrameSize(data []byte) int {
	if len(data) < 4 || data[0] != 0xff || data[1]&0xe0 != 0xe0 {
		return 0
	}
	version, layer := (data[1]>>3)&3, (data[1]>>1)&3
	bitrateIndex, sampleIndex := int(data[2]>>4), int((data[2]>>2)&3)
	if version == 1 || layer != 1 || bitrateIndex == 0 || bitrateIndex == 15 || sampleIndex == 3 {
		return 0
	}
	bitrates := []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	sampleRate, multiplier := []int{44100, 48000, 32000}[sampleIndex], 144
	if version != 3 {
		bitrates = []int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
		sampleRate, multiplier = sampleRate/2, 72
		if version == 0 {
			sampleRate /= 2
		}
	}
	return multiplier*bitrates[bitrateIndex]*1000/sampleRate + int((data[2]>>1)&1)
}

func validAttachmentMP3(data []byte) bool {
	offset := 0
	if bytes.HasPrefix(data, []byte("ID3")) {
		if len(data) < 10 || data[3] < 2 || data[3] > 4 {
			return false
		}
		size := 0
		for _, b := range data[6:10] {
			if b&0x80 != 0 {
				return false
			}
			size = size<<7 | int(b)
		}
		offset = 10 + size
		if data[3] == 4 && data[5]&0x10 != 0 {
			offset += 10
		}
	}
	frames := 0
	for offset < len(data) {
		if len(data)-offset == 128 && string(data[offset:offset+3]) == "TAG" {
			return frames >= 2
		}
		size := attachmentMP3FrameSize(data[offset:])
		if size < 4 || size > len(data)-offset {
			return false
		}
		offset += size
		frames++
	}
	return frames >= 2
}

func validAttachmentMP4(data []byte) bool {
	ftyp, movie, payload, video := false, false, false, false
	boxes := 0
	var walk func([]byte, int) bool
	walk = func(part []byte, depth int) bool {
		if depth > 6 {
			return false
		}
		for len(part) > 0 {
			boxes++
			if len(part) < 8 || boxes > 10000 {
				return false
			}
			size, header := uint64(binary.BigEndian.Uint32(part)), 8
			if size == 1 {
				if len(part) < 16 {
					return false
				}
				size, header = binary.BigEndian.Uint64(part[8:]), 16
			} else if size == 0 {
				size = uint64(len(part))
			}
			if size < uint64(header) || size > uint64(len(part)) {
				return false
			}
			kind, body := string(part[4:8]), part[header:int(size)]
			switch {
			case depth == 0 && kind == "ftyp":
				if ftyp || len(body) < 8 || len(body)%4 != 0 {
					return false
				}
				for index := 0; index < len(body); index += 4 {
					if index == 4 {
						continue
					}
					brand := string(body[index : index+4])
					if brand == "isom" || brand == "iso2" || brand == "iso3" || brand == "iso4" || brand == "iso5" || brand == "iso6" || brand == "mp41" || brand == "mp42" || brand == "avc1" || brand == "dash" || brand == "M4V " {
						ftyp = true
					}
				}
			case depth == 0 && kind == "mdat":
				payload = payload || len(body) > 0
			case (depth == 0 && kind == "moov") || (depth == 1 && kind == "trak") || (depth == 2 && kind == "mdia"):
				if kind == "moov" && depth == 0 {
					movie = true
				}
				if !walk(body, depth+1) {
					return false
				}
			case kind == "hdlr" && depth == 3:
				video = video || (len(body) >= 12 && string(body[8:12]) == "vide")
			}
			part = part[int(size):]
		}
		return true
	}
	return walk(data, 0) && ftyp && movie && payload && video
}

func attachmentName(name, mediaType string) string {
	ext := map[string]string{"application/pdf": ".pdf", "audio/wav": ".wav", "audio/mpeg": ".mp3", "video/mp4": ".mp4"}[mediaType]
	if len(name) == 0 || len(name) > 96 || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\:\x00") || !strings.EqualFold(path.Ext(name), ext) {
		return "attachment" + ext
	}
	for _, character := range name {
		if !((character >= 'A' && character <= 'Z') || (character >= 'a' && character <= 'z') || (character >= '0' && character <= '9') || character == '.' || character == '_' || character == '-') {
			return "attachment" + ext
		}
	}
	if !((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z') || (name[0] >= '0' && name[0] <= '9')) {
		return "attachment" + ext
	}
	return name
}

func decodeAttachmentReference(value, declared string) ([]byte, string, error) {
	if len(value) > base64.StdEncoding.EncodedLen(maxAttachmentBytes)+128 {
		return nil, "", inputError("attachment_too_large")
	}
	encoded := value
	if strings.HasPrefix(value, "data:") {
		header, body, ok := strings.Cut(value, ",")
		if !ok || !strings.HasSuffix(header, ";base64") {
			return nil, "", inputError("invalid_attachment_reference")
		}
		dataMIME := strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
		if attachmentMIME(dataMIME) == "" || (declared != "" && attachmentMIME(declared) != attachmentMIME(dataMIME)) {
			return nil, "", inputError("attachment_mime_mismatch")
		}
		declared, encoded = dataMIME, body
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, "", inputError("invalid_attachment_reference")
	}
	actual, err := validateAttachmentData(data, declared)
	return data, actual, err
}

func (ms *mediaService) resolveAttachments(ctx context.Context, owner string, sources []attachmentSource) ([]validatedAttachment, error) {
	return ms.resolveAttachmentsWithFetcher(ctx, owner, sources, fetchPublicAttachment)
}

func (ms *mediaService) resolveAttachmentsWithFetcher(ctx context.Context, owner string, sources []attachmentSource, fetch attachmentFetcher) ([]validatedAttachment, error) {
	if len(sources) > maxAttachments {
		return nil, inputError("too_many_attachments")
	}
	result, total := make([]validatedAttachment, 0, len(sources)), 0
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if source.Kind != "" && source.Kind != "audio" && source.Kind != "video" && source.Kind != "document" {
			return nil, inputError("unsupported_attachment_kind")
		}
		var data []byte
		var actual string
		var err error
		name := source.Name
		switch {
		case source.Data != nil:
			if source.Value != "" {
				return nil, inputError("invalid_attachment_reference")
			}
			data = source.Data
			actual, err = validateAttachmentData(data, source.Mime)
		case fileIDPattern.MatchString(source.Value):
			record := ms.getFile(source.Value, owner)
			if record == nil || attachmentMIME(record.Mime) == "" {
				return nil, inputError("attachment_unavailable")
			}
			filePath, pathErr := ms.filePath(record)
			if pathErr != nil {
				return nil, inputError("attachment_unavailable")
			}
			file, openErr := os.Open(filePath)
			if openErr != nil {
				return nil, inputError("attachment_unavailable")
			}
			data, err = io.ReadAll(io.LimitReader(file, maxAttachmentBytes+1))
			file.Close()
			if err == nil {
				actual, err = validateAttachmentData(data, record.Mime)
			}
			if name == "" {
				name = record.Filename
			}
		case strings.HasPrefix(source.Value, "https:"):
			if _, err = validateReferenceURL(source.Value); err != nil {
				return nil, err
			}
			data, actual, err = fetch(ctx, source.Value)
			if err == nil {
				actual, err = validateAttachmentData(data, actual)
			}
		default:
			data, actual, err = decodeAttachmentReference(source.Value, source.Mime)
		}
		if err != nil {
			return nil, err
		}
		if source.Mime != "" {
			if _, err := validateAttachmentData(data, source.Mime); err != nil {
				return nil, err
			}
		}
		if (source.Kind == "audio" && !strings.HasPrefix(actual, "audio/")) || (source.Kind == "video" && actual != "video/mp4") || (source.Kind == "document" && actual != "application/pdf") {
			return nil, inputError("attachment_type_mismatch")
		}
		total += len(data)
		if total > maxAttachmentTotalBytes {
			return nil, inputError("attachments_too_large")
		}
		result = append(result, validatedAttachment{Data: data, Mime: actual, Name: attachmentName(name, actual)})
	}
	return result, nil
}

// Only transport policy is shared with the existing image path. This accepts
// no caller-supplied HTTP client, credentials, proxy, redirect override or CA.
func fetchPublicAttachment(ctx context.Context, raw string) ([]byte, string, error) {
	if _, err := validateReferenceURL(raw); err != nil {
		return nil, "", err
	}
	transport := &http.Transport{Proxy: nil, DisableCompression: true, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || port != "443" {
			return nil, errors.New("attachment target rejected")
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, errors.New("attachment DNS failed")
		}
		for _, ip := range ips {
			if !publicReferenceIP(ip) {
				return nil, errors.New("attachment target rejected")
			}
		}
		var last error
		for _, ip := range ips {
			connection, dialErr := (&net.Dialer{Timeout: 8 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return connection, nil
			}
			last = dialErr
		}
		return nil, last
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 25 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("attachment redirect limit")
		}
		_, err := validateReferenceURL(req.URL.String())
		return err
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, "", inputError("unsafe_reference_url")
	}
	req.Header.Set("Accept", "application/pdf,audio/wav,audio/mpeg,video/mp4")
	req.Header.Set("User-Agent", "Muse-Local-Attachment/1")
	response, err := client.Do(req)
	if err != nil {
		return nil, "", inputError("attachment_download_failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength > maxAttachmentBytes || (response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity") {
		return nil, "", inputError("attachment_download_failed")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAttachmentBytes+1))
	if err != nil || (response.ContentLength >= 0 && int64(len(data)) != response.ContentLength) {
		return nil, "", inputError("attachment_download_failed")
	}
	actual, err := validateAttachmentData(data, response.Header.Get("Content-Type"))
	return data, actual, err
}

// parseChatAttachmentPart recognises the local compatibility contract only.
// Root must connect these types to a verified consumer item schema separately.
func parseChatAttachmentPart(raw json.RawMessage) (attachmentSource, error) {
	var part struct {
		Type       string          `json:"type"`
		InputAudio json.RawMessage `json:"input_audio"`
		File       json.RawMessage `json:"file"`
		VideoURL   json.RawMessage `json:"video_url"`
	}
	decode := func(raw json.RawMessage, value any) error {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(value) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			return inputError("invalid_attachment_reference")
		}
		return nil
	}
	if decode(raw, &part) != nil {
		return attachmentSource{}, inputError("invalid_attachment_reference")
	}
	source := attachmentSource{}
	switch part.Type {
	case "input_audio":
		if len(part.InputAudio) == 0 || len(part.File) > 0 || len(part.VideoURL) > 0 {
			return source, inputError("invalid_attachment_reference")
		}
		var audio struct {
			Data, Format, URL string
			FileID            string `json:"file_id"`
		}
		if decode(part.InputAudio, &audio) != nil {
			return source, inputError("invalid_attachment_reference")
		}
		source.Kind = "audio"
		if audio.Format != "" {
			source.Mime = map[string]string{"wav": "audio/wav", "mp3": "audio/mpeg"}[audio.Format]
			if source.Mime == "" {
				return source, inputError("unsupported_attachment_format")
			}
		}
		values := []string{audio.Data, audio.URL, audio.FileID}
		for _, value := range values {
			if value != "" {
				if source.Value != "" {
					return source, inputError("invalid_attachment_reference")
				}
				source.Value = value
			}
		}
		if source.Value == "" || (audio.Data != "" && audio.Format == "") {
			return source, inputError("invalid_attachment_reference")
		}
	case "file":
		if len(part.File) == 0 || len(part.InputAudio) > 0 || len(part.VideoURL) > 0 {
			return source, inputError("invalid_attachment_reference")
		}
		var file struct {
			FileID   string `json:"file_id"`
			FileData string `json:"file_data"`
			FileURL  string `json:"file_url"`
			Filename string `json:"filename"`
		}
		if decode(part.File, &file) != nil {
			return source, inputError("invalid_attachment_reference")
		}
		for _, value := range []string{file.FileID, file.FileData, file.FileURL} {
			if value != "" {
				if source.Value != "" {
					return source, inputError("invalid_attachment_reference")
				}
				source.Value = value
			}
		}
		source.Name = file.Filename
		if source.Value == "" {
			return source, inputError("invalid_attachment_reference")
		}
	case "video_url":
		if len(part.VideoURL) == 0 || len(part.InputAudio) > 0 || len(part.File) > 0 {
			return source, inputError("invalid_attachment_reference")
		}
		source.Kind, source.Mime = "video", "video/mp4"
		if json.Unmarshal(part.VideoURL, &source.Value) != nil {
			var video struct {
				URL string `json:"url"`
			}
			if decode(part.VideoURL, &video) != nil {
				return source, inputError("invalid_attachment_reference")
			}
			source.Value = video.URL
		}
		if source.Value == "" {
			return source, inputError("invalid_attachment_reference")
		}
	default:
		return source, inputError("unsupported_attachment_part")
	}
	return source, nil
}
