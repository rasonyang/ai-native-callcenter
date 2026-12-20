// SPDX-License-Identifier: Apache-2.0

package partysim

import "github.com/rasonyang/ai-native-callcenter/internal/media"

// testWAV builds a 16-bit mono PCM WAV at rate.
func testWAV(samples []int16, rate int) []byte {
	data := media.PCM16ToBytes(nil, samples)
	le32 := func(v uint32) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)} }
	le16 := func(v uint16) []byte { return []byte{byte(v), byte(v >> 8)} }
	var b []byte
	b = append(b, "RIFF"...)
	b = append(b, le32(uint32(36+len(data)))...)
	b = append(b, "WAVEfmt "...)
	b = append(b, le32(16)...)
	b = append(b, le16(1)...)
	b = append(b, le16(1)...)
	b = append(b, le32(uint32(rate))...)
	b = append(b, le32(uint32(rate*2))...)
	b = append(b, le16(2)...)
	b = append(b, le16(16)...)
	b = append(b, "data"...)
	b = append(b, le32(uint32(len(data)))...)
	return append(b, data...)
}
