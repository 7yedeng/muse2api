package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func attachmentPDFFixture() []byte {
	start := "%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n"
	return []byte(fmt.Sprintf("%sxref\n0 2\n0000000000 65535 f \n0000000009 00000 n \ntrailer\n<< /Root 1 0 R /Size 2 >>\nstartxref\n%d\n%%%%EOF\n", start, len(start)))
}

func attachmentWAVFixture(payload int) []byte {
	data := make([]byte, 44+payload)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 22050)
	binary.LittleEndian.PutUint32(data[28:], 44100)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(payload))
	return data
}

func attachmentMP3Fixture() []byte {
	frame := make([]byte, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0x00})
	return append(append([]byte{}, frame...), frame...)
}

func attachmentBox(kind string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out, uint32(len(out)))
	copy(out[4:], kind)
	copy(out[8:], body)
	return out
}

// This fixture exercises the ISO-BMFF hierarchy checks, not codec decoding.
func attachmentMP4Fixture(handler string) []byte {
	ftyp := attachmentBox("ftyp", []byte("isom\x00\x00\x00\x00mp42"))
	hdlr := attachmentBox("hdlr", append(make([]byte, 8), []byte(handler)...))
	moov := attachmentBox("moov", attachmentBox("trak", attachmentBox("mdia", hdlr)))
	return bytes.Join([][]byte{ftyp, moov, attachmentBox("mdat", []byte{1, 2, 3, 4})}, nil)
}

func TestAttachmentContainerAndMIMEs(t *testing.T) {
	for _, tc := range []struct {
		name, mime, want string
		data             []byte
	}{
		{"pdf", "application/pdf", "application/pdf", attachmentPDFFixture()},
		{"wav", "audio/wav", "audio/wav", attachmentWAVFixture(8)},
		{"wav alias", "audio/x-wav", "audio/wav", attachmentWAVFixture(8)},
		{"wav MIME parameters", "audio/wav; rate=22050", "audio/wav", attachmentWAVFixture(8)},
		{"mp3", "audio/mpeg", "audio/mpeg", attachmentMP3Fixture()},
		{"mp3 alias", "audio/mp3", "audio/mpeg", attachmentMP3Fixture()},
		{"mp4", "video/mp4", "video/mp4", attachmentMP4Fixture("vide")},
		{"sniff", "", "application/pdf", attachmentPDFFixture()},
		{"generic binary", "application/octet-stream", "audio/wav", attachmentWAVFixture(8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateAttachmentData(tc.data, tc.mime)
			if err != nil || got != tc.want {
				t.Fatalf("got %q, err %v", got, err)
			}
		})
	}
}

func TestAttachmentRejectsSpoofedTruncatedAndUnsupportedContainers(t *testing.T) {
	badRate := attachmentWAVFixture(8)
	binary.LittleEndian.PutUint32(badRate[28:], 99)
	badRIFF := attachmentWAVFixture(8)
	binary.LittleEndian.PutUint32(badRIFF[4:], 1)
	badChunk := attachmentWAVFixture(8)
	binary.LittleEndian.PutUint32(badChunk[40:], 900000)
	badID3 := append([]byte("ID3\x04\x00\x00\xff\x00\x00\x00"), attachmentMP3Fixture()...)
	badMP4 := attachmentMP4Fixture("vide")
	binary.BigEndian.PutUint32(badMP4, uint32(len(badMP4)+100))
	for _, tc := range []struct {
		name, declared string
		data           []byte
	}{
		{"empty", "audio/wav", nil},
		{"too big", "audio/wav", make([]byte, maxAttachmentBytes+1)},
		{"extension or MIME alone", "application/pdf", []byte("this is not a PDF")},
		{"mismatched MIME", "application/pdf", attachmentWAVFixture(8)},
		{"bad MIME", "audio/wav; broken", attachmentWAVFixture(8)},
		{"wrong PDF version", "application/pdf", []byte("%PDF-9.0\n1 0 obj\nendobj\nstartxref\n1\n%%EOF")},
		{"PDF missing EOF", "application/pdf", bytes.TrimSuffix(attachmentPDFFixture(), []byte("%%EOF\n"))},
		{"PDF xref outside file", "application/pdf", bytes.ReplaceAll(attachmentPDFFixture(), []byte("startxref\n"), []byte("startxref\n999999"))},
		{"WAV byte rate", "audio/wav", badRate},
		{"WAV RIFF length", "audio/wav", badRIFF},
		{"WAV chunk length", "audio/wav", badChunk},
		{"WAV truncated", "audio/wav", attachmentWAVFixture(8)[:47]},
		{"MP3 one header", "audio/mpeg", []byte{0xff, 0xfb, 0x90, 0}},
		{"MP3 one frame", "audio/mpeg", attachmentMP3Fixture()[:417]},
		{"MP3 truncated frame", "audio/mpeg", attachmentMP3Fixture()[:800]},
		{"MP3 malformed ID3", "audio/mpeg", badID3},
		{"MP4 truncated box", "video/mp4", badMP4},
		{"MP4 audio only", "video/mp4", attachmentMP4Fixture("soun")},
		{"MP4 header only", "video/mp4", attachmentBox("ftyp", []byte("isom\x00\x00\x00\x00mp42"))},
		{"image not attachment", "image/png", imageBytes(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := validateAttachmentData(tc.data, tc.declared); err == nil {
				t.Fatal("invalid container accepted")
			}
		})
	}
}

func TestAttachmentReferencesAndNames(t *testing.T) {
	wav := attachmentWAVFixture(8)
	encoded := base64.StdEncoding.EncodeToString(wav)
	for _, value := range []string{encoded, "data:audio/wav;base64," + encoded} {
		data, actual, err := decodeAttachmentReference(value, "audio/wav")
		if err != nil || actual != "audio/wav" || !bytes.Equal(data, wav) {
			t.Fatalf("reference failed: mime=%s err=%v", actual, err)
		}
	}
	for _, value := range []string{"data:audio/wav," + encoded, "data:video/mp4;base64," + encoded, "https://example.com/file.wav", "not-base64", "data:audio/wav;base64,"} {
		if _, _, err := decodeAttachmentReference(value, "audio/wav"); err == nil {
			t.Fatalf("invalid reference accepted: %s", value)
		}
	}
	for _, name := range []string{"../probe.wav", "C:\\probe.wav", "/probe.wav", "..wav", ".hidden.wav", "测试.wav", "sound.mp3"} {
		if got := attachmentName(name, "audio/wav"); got != "attachment.wav" {
			t.Fatalf("unsafe basename %q -> %q", name, got)
		}
	}
	if got := attachmentName("probe-01.WAV", "audio/wav"); got != "probe-01.WAV" {
		t.Fatalf("valid name changed to %q", got)
	}
}

func TestAttachmentPartParsing(t *testing.T) {
	for _, tc := range []struct {
		body, kind, value, mime string
	}{
		{`{"type":"input_audio","input_audio":{"data":"abc","format":"wav"}}`, "audio", "abc", "audio/wav"},
		{`{"type":"input_audio","input_audio":{"file_id":"file-abc","format":"mp3"}}`, "audio", "file-abc", "audio/mpeg"},
		{`{"type":"input_audio","input_audio":{"url":"https://example.com/a.wav"}}`, "audio", "https://example.com/a.wav", ""},
		{`{"type":"file","file":{"file_id":"file-abc","filename":"test.pdf"}}`, "", "file-abc", ""},
		{`{"type":"file","file":{"file_data":"abc","filename":"test.pdf"}}`, "", "abc", ""},
		{`{"type":"video_url","video_url":{"url":"https://example.com/a.mp4"}}`, "video", "https://example.com/a.mp4", "video/mp4"},
		{`{"type":"video_url","video_url":"data:video/mp4;base64,abc"}`, "video", "data:video/mp4;base64,abc", "video/mp4"},
	} {
		source, err := parseChatAttachmentPart(json.RawMessage(tc.body))
		if err != nil || source.Kind != tc.kind || source.Value != tc.value || source.Mime != tc.mime {
			t.Fatalf("parse failed %s: %+v %v", tc.body, source, err)
		}
	}
	for _, body := range []string{
		`{"type":"input_audio","input_audio":{"data":"abc"}}`,
		`{"type":"input_audio","input_audio":{"data":"abc","format":"flac"}}`,
		`{"type":"input_audio","input_audio":{"data":"abc","format":"wav","file_id":"file-abc"}}`,
		`{"type":"input_audio","input_audio":{"url":"https://example.com/a.wav","authorization":"secret"}}`,
		`{"type":"file","file":{"file_data":"abc","file_url":"https://example.com/a.pdf"}}`,
		`{"type":"file","file":{"file_data":"abc"},"video_url":"abc"}`,
		`{"type":"file","file":null}`,
		`{"type":"video_url","video_url":{"url":"https://example.com/a.mp4","fps":1}}`,
		`{"type":"video_url","video_url":null}`,
		`{"type":"image_url","image_url":"abc"}`,
		`{"type":"file","file":{"file_id":"file-abc"},"extra":true}`,
		`{"type":"file","file":{"file_id":"file-abc"}} {}`,
	} {
		if _, err := parseChatAttachmentPart(json.RawMessage(body)); err == nil {
			t.Fatalf("invalid shape accepted: %s", body)
		}
	}
}

func TestAttachmentResolutionOwnerIsolationAndContainerRevalidation(t *testing.T) {
	g, client := mediaFixture(t)
	id := "file-" + strings.Repeat("a", 48)
	data := attachmentPDFFixture()
	record := &storedMediaFile{ID: id, Owner: "owner-a", Filename: "document.pdf", DiskName: id + ".pdf", Mime: "application/pdf", Bytes: int64(len(data)), Purpose: "user_data"}
	g.media.files[id] = record
	if err := os.WriteFile(filepath.Join(g.media.filesDir, record.DiskName), data, 0600); err != nil {
		t.Fatal(err)
	}
	sources := []attachmentSource{{Value: id}}
	resolved, err := g.media.resolveAttachments(context.Background(), "owner-a", sources)
	if err != nil || len(resolved) != 1 || resolved[0].Name != "document.pdf" || !bytes.Equal(resolved[0].Data, data) {
		t.Fatalf("owned reference failed: %+v %v", resolved, err)
	}
	if _, err := g.media.resolveAttachments(context.Background(), "owner-b", sources); err == nil {
		t.Fatal("cross-owner reference accepted")
	}
	if err := os.WriteFile(filepath.Join(g.media.filesDir, record.DiskName), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.media.resolveAttachments(context.Background(), "owner-a", sources); err == nil {
		t.Fatal("changed file bypassed container validation")
	}
	if client.calls.Load() != 0 || client.generateCalls.Load() != 0 {
		t.Fatal("normalising attachments submitted an upstream request")
	}
}

func TestAttachmentResolutionBoundariesAndPublicURLPolicy(t *testing.T) {
	g, _ := mediaFixture(t)
	wav := attachmentWAVFixture(8)
	inline := attachmentSource{Data: wav, Mime: "audio/wav", Kind: "audio", Name: "probe.wav"}
	if _, err := g.media.resolveAttachments(context.Background(), "owner", []attachmentSource{inline, inline, inline, inline, inline}); err == nil {
		t.Fatal("five attachments accepted")
	}
	large := attachmentSource{Data: attachmentWAVFixture(maxAttachmentBytes - 42), Kind: "audio"}
	if _, err := g.media.resolveAttachments(context.Background(), "owner", []attachmentSource{large}); err == nil || err.Error() != "attachment_too_large" {
		t.Fatalf("inline single-file limit failed: %v", err)
	}
	wrongKind := inline
	wrongKind.Kind = "video"
	if _, err := g.media.resolveAttachments(context.Background(), "owner", []attachmentSource{wrongKind}); err == nil {
		t.Fatal("audio accepted as video")
	}
	calls := 0
	fetch := func(context.Context, string) ([]byte, string, error) {
		calls++
		return wav, "audio/wav", nil
	}
	for _, raw := range []string{"https://127.0.0.1/a.wav", "https://localhost/a.wav", "https://169.254.169.254/a.wav", "https://example.com:8443/a.wav", "https://name:password@example.com/a.wav"} {
		if _, err := g.media.resolveAttachmentsWithFetcher(context.Background(), "owner", []attachmentSource{{Value: raw}}, fetch); err == nil {
			t.Fatalf("unsafe URL accepted: %s", raw)
		}
	}
	if calls != 0 {
		t.Fatal("unsafe URL reached downloader")
	}
	got, err := g.media.resolveAttachmentsWithFetcher(context.Background(), "owner", []attachmentSource{{Value: "https://example.com/a.wav", Kind: "audio"}}, fetch)
	if err != nil || len(got) != 1 || calls != 1 || !bytes.Equal(got[0].Data, wav) {
		t.Fatalf("public reference failed: calls=%d err=%v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.media.resolveAttachmentsWithFetcher(ctx, "owner", []attachmentSource{{Value: "https://example.com/a.wav"}}, fetch); err == nil || calls != 1 {
		t.Fatal("cancelled resolution reached downloader")
	}
}
