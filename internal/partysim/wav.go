// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// Engine is a speech-synthesis engine for the audio cache.
type Engine interface {
	// Name identifies the engine in the cache key.
	Name() string
	// Model identifies the model in the cache key.
	Model() string
	// Voice resolves the voice for language; empty picks the engine's default.
	// ok is false when the engine does not render language.
	Voice(language, voice string) (resolved string, ok bool)
	// Synthesize returns the WAV the engine produced for text.
	Synthesize(ctx context.Context, text, language, voice string) ([]byte, error)
}

// readWAVSamples reads a 16-bit mono PCM WAV at any rate.
func readWAVSamples(data []byte) ([]int16, int, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, errors.New("not a RIFF/WAVE file")
	}
	var format []byte
	for pos := 12; pos+8 <= len(data); {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		body := data[pos+8 : min(pos+8+size, len(data))]
		switch id {
		case "fmt ":
			format = body
		case "data":
			if len(format) < 16 {
				return nil, 0, errors.New("data chunk before fmt chunk")
			}
			tag := binary.LittleEndian.Uint16(format[0:2])
			channels := binary.LittleEndian.Uint16(format[2:4])
			rate := int(binary.LittleEndian.Uint32(format[4:8]))
			bits := binary.LittleEndian.Uint16(format[14:16])
			if tag != 1 || channels != 1 || bits != 16 || rate <= 0 {
				return nil, 0, fmt.Errorf("want 16-bit mono PCM WAV, got tag %d, %d channel(s), %d Hz, %d bit",
					tag, channels, rate, bits)
			}
			return media.BytesToPCM16(nil, body[:len(body)&^1]), rate, nil
		}
		pos += 8 + size + size&1
	}
	return nil, 0, errors.New("no data chunk")
}

// wav8k writes samples as an 8 kHz mono 16-bit PCM WAV.
func wav8k(samples []int16) []byte {
	data := media.PCM16ToBytes(nil, samples)
	le32 := func(v uint32) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)} }
	le16 := func(v uint16) []byte { return []byte{byte(v), byte(v >> 8)} }
	var b []byte
	b = append(b, "RIFF"...)
	b = append(b, le32(uint32(36+len(data)))...)
	b = append(b, "WAVEfmt "...)
	b = append(b, le32(16)...)
	b = append(b, le16(1)...) // PCM
	b = append(b, le16(1)...) // mono
	b = append(b, le32(uint32(media.RateTelephone))...)
	b = append(b, le32(media.RateTelephone*2)...)
	b = append(b, le16(2)...)
	b = append(b, le16(16)...)
	b = append(b, "data"...)
	b = append(b, le32(uint32(len(data)))...)
	return append(b, data...)
}

// convertTo8k converts a WAV to 8 kHz mono 16-bit PCM.
func convertTo8k(wav []byte) ([]byte, error) {
	samples, rate, err := readWAVSamples(wav)
	if err != nil {
		return nil, err
	}
	conv, err := media.NewConverter(media.PCM16Format(rate), media.PCM16Format(media.RateTelephone))
	if err != nil {
		return nil, err
	}
	out := conv.Convert(nil, media.PCM16ToBytes(nil, samples))
	return wav8k(media.BytesToPCM16(nil, out)), nil
}
