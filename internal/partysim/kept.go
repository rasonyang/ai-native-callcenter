// SPDX-License-Identifier: Apache-2.0

package partysim

import (
	"math"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// KeptAudio is the audio a party received, kept as one 8 kHz mono 16-bit PCM
// stream beside the Downlink measurement: sample 0 is the dialog's INVITE and
// a frame handled at afterInviteMs (the stamp the downlink's runs get) is
// decoded and written from the sample afterInviteMs falls on, rounded. Where
// two frames overlap the later one wins, a sample no frame was written to is
// silence, and the stream ends with the last frame.
type KeptAudio struct {
	law     media.Law
	samples []int16
	frames  int
}

// NewKeptAudio returns empty kept audio for a dialog that negotiated law.
func NewKeptAudio(law media.Law) *KeptAudio { return &KeptAudio{law: law} }

// AddFrame decodes frame and writes it at its handled stamp, in milliseconds
// after the INVITE on the dialog's clock.
func (k *KeptAudio) AddFrame(frame []byte, afterInviteMs float64) {
	decoded := k.law.Decode(nil, frame)
	if len(decoded) == 0 {
		return
	}
	start := int(math.Round(afterInviteMs * float64(media.RateTelephone) / 1000))
	end := start + len(decoded)
	if end > len(k.samples) {
		if end <= cap(k.samples) {
			k.samples = k.samples[:end]
		} else {
			grown := make([]int16, end, max(end, 2*cap(k.samples)))
			copy(grown, k.samples)
			k.samples = grown
		}
	}
	copy(k.samples[start:end], decoded)
	k.frames++
}

// WAV answers with the kept audio as an 8 kHz mono 16-bit PCM WAV, or nil when
// no frame was handled.
func (k *KeptAudio) WAV() []byte {
	if k.frames == 0 {
		return nil
	}
	return wav8k(k.samples)
}
