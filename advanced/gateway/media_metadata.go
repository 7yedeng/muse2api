package main

import (
	"encoding/binary"
	"io"
)

// mp4VideoMetadata reads bounded ISO BMFF metadata from the stored file. It is
// not a decoder or proof of playability. A video track, media data and a complete
// non-fragmented container are required before exposing a measured duration.
func mp4VideoMetadata(r io.ReaderAt, size int64) (width, height int, seconds float64) {
	const maxMoovBytes = 64 << 20
	var moov []byte
	var hasType, hasData, fragmented bool
	for off, count := int64(0), 0; off < size; count++ {
		if count >= 4096 || size-off < 8 {
			return 0, 0, 0
		}
		var header [16]byte
		if _, err := r.ReadAt(header[:8], off); err != nil {
			return 0, 0, 0
		}
		length, headerSize := uint64(binary.BigEndian.Uint32(header[:4])), int64(8)
		if length == 1 {
			if size-off < 16 {
				return 0, 0, 0
			}
			if _, err := r.ReadAt(header[8:], off+8); err != nil {
				return 0, 0, 0
			}
			length, headerSize = binary.BigEndian.Uint64(header[8:]), 16
		} else if length == 0 {
			length = uint64(size - off)
		}
		if length < uint64(headerSize) || length > uint64(size-off) {
			return 0, 0, 0
		}
		bodySize := int64(length) - headerSize
		switch string(header[4:8]) {
		case "ftyp":
			hasType = bodySize >= 8
		case "mdat":
			hasData = hasData || bodySize > 0
		case "moof":
			fragmented = true
		case "moov":
			if moov != nil || bodySize > maxMoovBytes {
				return 0, 0, 0
			}
			moov = make([]byte, bodySize)
			if _, err := r.ReadAt(moov, off+headerSize); err != nil {
				return 0, 0, 0
			}
		}
		off += int64(length)
	}
	if !hasType || !hasData || len(moov) == 0 {
		return 0, 0, 0
	}
	valid := mp4Boxes(moov, func(kind string, body []byte) bool {
		switch kind {
		case "mvex":
			fragmented = true
		case "trak":
			w, h, duration, video, ok := mp4TrackMetadata(body)
			if !ok {
				return false
			}
			if video {
				if width == 0 && height == 0 {
					width, height = w, h
				}
				seconds = max(seconds, duration)
			}
		}
		return true
	})
	if !valid {
		return 0, 0, 0
	}
	if fragmented {
		// Fragment durations require sample/timeline processing. Do not use a
		// placeholder mdhd value or the SDK's less strict mvhd fallback.
		seconds = 0
	}
	return width, height, seconds
}

// mp4Boxes only walks one level; callers choose the fixed-depth paths to read.
func mp4Boxes(data []byte, visit func(string, []byte) bool) bool {
	for count := 0; len(data) > 0; count++ {
		if count >= 4096 || len(data) < 8 {
			return false
		}
		length, headerSize := uint64(binary.BigEndian.Uint32(data[:4])), 8
		if length == 1 {
			if len(data) < 16 {
				return false
			}
			length, headerSize = binary.BigEndian.Uint64(data[8:16]), 16
		} else if length == 0 {
			length = uint64(len(data))
		}
		if length < uint64(headerSize) || length > uint64(len(data)) {
			return false
		}
		if !visit(string(data[4:8]), data[headerSize:int(length)]) {
			return false
		}
		data = data[int(length):]
	}
	return true
}

func mp4TrackMetadata(data []byte) (width, height int, seconds float64, video, valid bool) {
	valid = mp4Boxes(data, func(kind string, body []byte) bool {
		switch kind {
		case "tkhd":
			if len(body) >= 84 && body[0] == 0 {
				width, height = int(binary.BigEndian.Uint32(body[76:80])>>16), int(binary.BigEndian.Uint32(body[80:84])>>16)
			} else if len(body) >= 96 && body[0] == 1 {
				width, height = int(binary.BigEndian.Uint32(body[88:92])>>16), int(binary.BigEndian.Uint32(body[92:96])>>16)
			}
		case "mdia":
			return mp4Boxes(body, func(kind string, body []byte) bool {
				switch kind {
				case "hdlr":
					video = len(body) >= 12 && string(body[8:12]) == "vide"
				case "mdhd":
					var scale uint32
					var duration uint64
					if len(body) >= 24 && body[0] == 0 {
						scale = binary.BigEndian.Uint32(body[12:16])
						value := binary.BigEndian.Uint32(body[16:20])
						if value != ^uint32(0) {
							duration = uint64(value)
						}
					} else if len(body) >= 36 && body[0] == 1 {
						scale = binary.BigEndian.Uint32(body[20:24])
						value := binary.BigEndian.Uint64(body[24:32])
						if value != ^uint64(0) {
							duration = value
						}
					}
					if scale > 0 {
						seconds = float64(duration) / float64(scale)
					}
				}
				return true
			})
		}
		return true
	})
	return
}
