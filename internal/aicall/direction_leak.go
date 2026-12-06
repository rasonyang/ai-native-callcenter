// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"bytes"
	"unicode"
	"unicode/utf8"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// The direction leak guard (#797), the third kind of turn the tool-talk gate
// judges (tool_talk.go). To have a model say a line as written the client
// directs it ("say exactly this, word for word…", provider.SayExactly and its
// kin), and a model sometimes reads the direction out: one live call played the
// whole of it to the callee, after two words of its own. A turn whose words
// contain the wording of a direction (provider.DirectionMarkers) anywhere, not
// only at the start, has leaked it.
//
// The words are judged as the gate normalizes them (appendToolTalkNorm), so
// punctuation, spacing, case and full-width forms never matter. On an engine
// whose transcript leads its audio (Profile.TranscriptLeadsAudio, qwen) the
// turn ends at the marker's start: the words from there on are cut from
// turnText and from every BOT_SAID, so no judge and no transcript row ever
// sees them, and the audio from the moment the marker is known is dropped as it
// comes, what is held with it. Audio already released, the words before the
// marker, plays out; nothing is flushed, and nothing is sent to the provider. A
// turn none of which was played is a dropped turn as tool talk's is. Every
// other engine only counts.
//
// The scan runs over the turn's kept words (at most maxTurnTextBytes) on every
// delta, so a marker split across deltas is found when its last piece arrives.
// Its buffers are made once and the scan allocates nothing after the first
// turn that has grown them.

// directionLeak finds a direction's wording in a turn's words.
type directionLeak struct {
	// markers are provider.DirectionMarkers, normalized.
	markers [][]byte
	// norm is the words scanned, normalized, and offs the byte offset in the
	// raw words at which the rune of each byte of norm began.
	norm []byte
	offs []int32
	// isHit says the turn's words contain a marker, for good until the turn
	// ends (reset).
	isHit bool
}

// newDirectionLeak is the judge of the provider's direction markers.
func newDirectionLeak() directionLeak {
	d := directionLeak{
		norm: make([]byte, 0, maxTurnTextBytes),
		offs: make([]int32, 0, maxTurnTextBytes),
	}
	for _, marker := range provider.DirectionMarkers() {
		if norm := appendToolTalkNorm(nil, marker); len(norm) > 0 {
			d.markers = append(d.markers, norm)
		}
	}
	return d
}

// reset starts a turn.
func (d *directionLeak) reset() { d.isHit = false }

// find returns the byte offset in raw at which the earliest marker's first
// letter begins, or -1 when raw contains no marker. raw is words as the session
// keeps them.
func (d *directionLeak) find(raw []byte) int {
	d.norm, d.offs = d.norm[:0], d.offs[:0]
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			before := len(d.norm)
			d.norm = utf8.AppendRune(d.norm, unicode.ToLower(r))
			for range len(d.norm) - before {
				d.offs = append(d.offs, int32(i))
			}
		}
		i += size
	}
	at := -1
	for _, marker := range d.markers {
		if j := bytes.Index(d.norm, marker); j >= 0 && (at < 0 || j < at) {
			at = j
		}
	}
	if at < 0 {
		return -1
	}
	return int(d.offs[at])
}
