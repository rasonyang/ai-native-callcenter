// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// frameOf encodes samples as one G.711 µ-law frame and returns the frame with
// the samples it decodes to.
func frameOf(samples []int16) (frame []byte, decoded []int16) {
	frame = media.LawMu.Encode(nil, samples)
	return frame, media.LawMu.Decode(nil, frame)
}

func ramp(n, base int) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(base + i)
	}
	return out
}

func TestKeptAudioWritesAFrameAtItsStampAndLeavesGapsAsSilence(t *testing.T) {
	k := NewKeptAudio(media.LawMu)
	first := ramp(media.FrameSamples, 1000)
	second := ramp(media.FrameSamples, -3000)
	firstFrame, firstDecoded := frameOf(first)
	secondFrame, secondDecoded := frameOf(second)

	k.AddFrame(firstFrame, 1000) // starts at sample 8000
	k.AddFrame(secondFrame, 1200)
	wav := k.WAV()
	if wav == nil {
		t.Fatal("no WAV was written after two frames")
	}
	if len(wav) < 44 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		t.Fatalf("not a RIFF/WAVE file: %q", wav[:min(len(wav), 12)])
	}
	if tag := uint16(wav[20]) | uint16(wav[21])<<8; tag != 1 {
		t.Errorf("format tag = %d, want 1 (PCM)", tag)
	}
	if channels := uint16(wav[22]) | uint16(wav[23])<<8; channels != 1 {
		t.Errorf("channels = %d, want 1", channels)
	}
	if rate := uint32(wav[24]) | uint32(wav[25])<<8 | uint32(wav[26])<<16 | uint32(wav[27])<<24; rate != 8000 {
		t.Errorf("rate = %d, want 8000", rate)
	}
	if bits := uint16(wav[34]) | uint16(wav[35])<<8; bits != 16 {
		t.Errorf("bits = %d, want 16", bits)
	}
	samples, rate, err := readWAVSamples(wav)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if rate != 8000 {
		t.Fatalf("read back rate = %d, want 8000", rate)
	}
	if want := 1200*8 + media.FrameSamples; len(samples) != want {
		t.Fatalf("samples = %d, want %d (the end of the last frame)", len(samples), want)
	}
	for i := 0; i < 8000; i++ {
		if samples[i] != 0 {
			t.Fatalf("sample %d before the first frame is %d, want silence", i, samples[i])
		}
	}
	for i, want := range firstDecoded {
		if got := samples[8000+i]; got != want {
			t.Fatalf("first frame sample %d = %d, want %d", i, got, want)
		}
	}
	for i := 8000 + len(firstDecoded); i < 1200*8; i++ {
		if samples[i] != 0 {
			t.Fatalf("sample %d in the gap is %d, want silence", i, samples[i])
		}
	}
	for i, want := range secondDecoded {
		if got := samples[1200*8+i]; got != want {
			t.Fatalf("second frame sample %d = %d, want %d", i, got, want)
		}
	}
}

func TestKeptAudioLaterOverlapWinsAndTheLastFrameEndsTheFile(t *testing.T) {
	k := NewKeptAudio(media.LawMu)
	first := ramp(media.FrameSamples, 2000)
	second := ramp(media.FrameSamples, -5000)
	firstFrame, firstDecoded := frameOf(first)
	secondFrame, secondDecoded := frameOf(second)

	k.AddFrame(firstFrame, 1000)  // sample 8000..8160
	k.AddFrame(secondFrame, 1005) // sample 8040..8200, overlapping 8040..8160
	samples, _, err := readWAVSamples(k.WAV())
	if err != nil {
		t.Fatal(err)
	}
	if want := 8040 + media.FrameSamples; len(samples) != want {
		t.Fatalf("samples = %d, want %d (the end of the later frame)", len(samples), want)
	}
	for i := 0; i < 40; i++ {
		if got, want := samples[8000+i], firstDecoded[i]; got != want {
			t.Fatalf("sample %d before the overlap = %d, want the first frame's %d", 8000+i, got, want)
		}
	}
	for i, want := range secondDecoded {
		if got := samples[8040+i]; got != want {
			t.Fatalf("overlapped sample %d = %d, want the later frame's %d", i, got, want)
		}
	}
}

func TestKeptAudioWithNoFrameHasNoFile(t *testing.T) {
	if wav := NewKeptAudio(media.LawMu).WAV(); wav != nil {
		t.Fatalf("kept audio with no frame wrote %d bytes", len(wav))
	}
}

func TestConversationHearFeedsItsKeptAudioOnItsOwnClock(t *testing.T) {
	c := NewConversation(nil, media.LawMu, 440, testBase, true)
	frame := loudFrame()
	c.Hear(frame, atMs(1000))
	samples, rate, err := readWAVSamples(c.KeptWAV())
	if err != nil {
		t.Fatal(err)
	}
	if rate != 8000 {
		t.Fatalf("rate = %d, want 8000", rate)
	}
	if got, wantEnd := len(samples), 1000*8+media.FrameSamples; got != wantEnd {
		t.Fatalf("samples = %d, want %d", got, wantEnd)
	}
	for i := 0; i < 8000; i++ {
		if samples[i] != 0 {
			t.Fatalf("sample %d before the frame is %d, want silence", i, samples[i])
		}
	}
	decoded := media.LawMu.Decode(nil, frame)
	for i, w := range decoded {
		if got := samples[8000+i]; got != w {
			t.Fatalf("frame sample %d = %d, want %d", i, got, w)
		}
	}
}

func TestConversationKeepsNoAudioUnlessAsked(t *testing.T) {
	c := NewConversation(nil, media.LawMu, 440, testBase, false)
	c.Hear(loudFrame(), atMs(1000))
	if wav := c.KeptWAV(); wav != nil {
		t.Fatalf("conversation with keeping off kept %d bytes", len(wav))
	}
}
