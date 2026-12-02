package yandex

import (
	"bytes"
	"testing"
)

func TestCanvasVP8FramePacketsDecode(t *testing.T) {
	gen := &CanvasVideoGenerator{width: 1920, height: 1080}
	dec := NewCanvasVideoDecoder(1920, 1080)

	cases := []struct {
		name         string
		keyframe     bool
		continuation bool
		payload      []byte
	}{
		{"keyframe", true, false, bytes.Repeat([]byte{0x11, 0x22}, 100)},
		{"interframe", false, false, bytes.Repeat([]byte{0x33, 0x44}, 150)},
		{"continuation", false, true, bytes.Repeat([]byte{0x55, 0x66}, 120)},
	}
	for _, tc := range cases {
		pkt := gen.GenerateFramePacket(tc.payload, 42, 7, tc.keyframe, tc.continuation)
		got, err := dec.DecodeFrame(pkt)
		if err != nil {
			t.Fatalf("%s: DecodeFrame error: %v", tc.name, err)
		}
		if !bytes.Equal(got, tc.payload) {
			t.Fatalf("%s: decoded %d bytes != want %d bytes", tc.name, len(got), len(tc.payload))
		}
	}
}
