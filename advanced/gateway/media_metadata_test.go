package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/CoolkHz/muse-protocol-go/muse"
)

func mp4MetadataBox(kind string, body ...[]byte) []byte {
	length := 8
	for _, part := range body {
		length += len(part)
	}
	out := binary.BigEndian.AppendUint32(nil, uint32(length))
	out = append(out, kind...)
	for _, part := range body {
		out = append(out, part...)
	}
	return out
}

func mp4MetadataTrack(handler string, width, height int, scale uint32, duration uint64, version byte) []byte {
	mdhd, tkhd := make([]byte, 24), make([]byte, 84)
	if version == 1 {
		mdhd, tkhd = make([]byte, 36), make([]byte, 96)
		mdhd[0], tkhd[0] = 1, 1
		binary.BigEndian.PutUint32(mdhd[20:24], scale)
		binary.BigEndian.PutUint64(mdhd[24:32], duration)
	} else {
		binary.BigEndian.PutUint32(mdhd[12:16], scale)
		binary.BigEndian.PutUint32(mdhd[16:20], uint32(duration))
	}
	binary.BigEndian.PutUint32(tkhd[len(tkhd)-8:], uint32(width)<<16)
	binary.BigEndian.PutUint32(tkhd[len(tkhd)-4:], uint32(height)<<16)
	hdlr := make([]byte, 24)
	copy(hdlr[8:12], handler)
	return mp4MetadataBox("trak", mp4MetadataBox("tkhd", tkhd), mp4MetadataBox("mdia", mp4MetadataBox("mdhd", mdhd), mp4MetadataBox("hdlr", hdlr)))
}

// These synthetic boxes test container measurements, not playable video. Real
// decode/playback acceptance must use an independently decoded media artifact.
func mp4MetadataFixture(width, height int, seconds float64) []byte {
	return bytes.Join([][]byte{
		mp4MetadataBox("ftyp", []byte("isom\x00\x00\x00\x00mp42")),
		mp4MetadataBox("mdat", []byte{1, 2, 3, 4}),
		mp4MetadataBox("moov", mp4MetadataTrack("vide", width, height, 1000, uint64(seconds*1000), 0)),
	}, nil)
}

func TestMP4VideoMetadataRequiresBoundedVideoTrack(t *testing.T) {
	container := func(moov []byte, extra ...[]byte) []byte {
		parts := [][]byte{mp4MetadataBox("ftyp", []byte("isom\x00\x00\x00\x00mp42")), mp4MetadataBox("mdat", []byte{1}), mp4MetadataBox("moov", moov)}
		return bytes.Join(append(parts, extra...), nil)
	}
	track := mp4MetadataTrack("vide", 1280, 720, 1000, 3250, 0)
	for _, tc := range []struct {
		name          string
		data          []byte
		width, height int
		seconds       float64
	}{
		{name: "fractional duration and moov at end", data: mp4MetadataFixture(1280, 720, 3.25), width: 1280, height: 720, seconds: 3.25},
		{name: "version one duration", data: container(mp4MetadataTrack("vide", 640, 360, 1000, 7125, 1)), width: 640, height: 360, seconds: 7.125},
		{name: "audio duration cannot replace video", data: container(bytes.Join([][]byte{mp4MetadataTrack("soun", 0, 0, 1000, 9000, 0), track}, nil)), width: 1280, height: 720, seconds: 3.25},
		{name: "no duration", data: mp4MetadataFixture(1280, 720, 0), width: 1280, height: 720},
		{name: "zero timescale", data: container(mp4MetadataTrack("vide", 1280, 720, 0, 3250, 0)), width: 1280, height: 720},
		{name: "unknown version zero duration", data: container(mp4MetadataTrack("vide", 1280, 720, 1000, uint64(^uint32(0)), 0)), width: 1280, height: 720},
		{name: "unknown version one duration", data: container(mp4MetadataTrack("vide", 1280, 720, 1000, ^uint64(0), 1)), width: 1280, height: 720},
		{name: "fragmented movie", data: container(bytes.Join([][]byte{track, mp4MetadataBox("mvex")}, nil)), width: 1280, height: 720},
		{name: "fragmented media", data: container(track, mp4MetadataBox("moof")), width: 1280, height: 720},
		{name: "header only is not measured video", data: videoBytes()},
		{name: "audio track only", data: container(mp4MetadataTrack("soun", 0, 0, 1000, 3250, 0))},
		{name: "movie duration alone is not video", data: container(mp4MetadataBox("mvhd", make([]byte, 100)))},
		{name: "missing media data", data: bytes.Join([][]byte{mp4MetadataBox("ftyp", []byte("isom\x00\x00\x00\x00mp42")), mp4MetadataBox("moov", track)}, nil)},
		{name: "truncated nested box", data: container(track[:len(track)-1])},
		{name: "truncated extended header", data: []byte{0, 0, 0, 1, 'm', 'o', 'o', 'v'}},
		{name: "overflowing extended length", data: append([]byte{0, 0, 0, 1, 'm', 'o', 'o', 'v'}, bytes.Repeat([]byte{255}, 8)...)},
		{name: "invalid short box", data: []byte{0, 0, 0, 4, 'f', 'r', 'e', 'e'}},
		{name: "trailing incomplete box", data: append(mp4MetadataFixture(1280, 720, 3.25), 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, h, duration := mp4VideoMetadata(bytes.NewReader(tc.data), int64(len(tc.data)))
			if w != tc.width || h != tc.height || duration != tc.seconds {
				t.Fatalf("got %dx%d %.3fs; want %dx%d %.3fs", w, h, duration, tc.width, tc.height, tc.seconds)
			}
		})
	}
}

func TestMP4VideoMetadataRejectsOversizedMoovWithoutReadingBody(t *testing.T) {
	// A reader exposing only the header ensures this path cannot allocate or
	// read a claimed unbounded moov body from an untrusted length field.
	const size = (64 << 20) + 9
	header := binary.BigEndian.AppendUint32(nil, size)
	header = append(header, "moov"...)
	if w, h, seconds := mp4VideoMetadata(bytes.NewReader(header), size); w != 0 || h != 0 || seconds != 0 {
		t.Fatal("oversized container metadata was accepted")
	}
}

func TestRegisterOutputMP4UsesStoredTrackMetadata(t *testing.T) {
	for _, tc := range []struct {
		name          string
		data          []byte
		width, height int
		seconds       float64
	}{
		{name: "stored metadata replaces supplied values", data: mp4MetadataFixture(1280, 720, 3.25), width: 1280, height: 720, seconds: 3.25},
		{name: "header does not inherit supplied duration", data: videoBytes()},
		{name: "missing stored duration remains unknown", data: mp4MetadataFixture(1280, 720, 0), width: 1280, height: 720},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := mediaFixture(t)
			if err := os.WriteFile(filepath.Join(g.media.mediaDir, "measured.mp4"), tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			record, err := g.media.registerOutput("fixture-owner", muse.Media{Filename: "measured.mp4", Mime: "video/mp4", Kind: "video", Width: 320, Height: 180, Seconds: 999})
			if err != nil || record == nil {
				t.Fatalf("registration failed: %v", err)
			}
			if record.Width != tc.width || record.Height != tc.height || record.Seconds != tc.seconds {
				t.Fatalf("supplied metadata survived actual-file probe: %+v", record)
			}
		})
	}
}
