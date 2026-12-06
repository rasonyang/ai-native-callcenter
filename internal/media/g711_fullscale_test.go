// SPDX-License-Identifier: Apache-2.0

package media

import (
	"crypto/sha256"
	"fmt"
	"math"
	"slices"
	"testing"
)

// quantStep is the spacing of the decoded levels in the segment of a code.
func quantStep(law Law, code byte) int {
	if law == LawAlaw {
		segment := int((code^0x55)>>4) & 0x07
		return 16 << max(segment-1, 0)
	}
	return 8 << (int(^code>>4) & 0x07)
}

// Every 16-bit sample, both laws: the decoded value keeps the sign and is
// within one quantisation step of the sample clipped to the law's range.
func TestEveryLinearSampleEncodesWithinOneStep(t *testing.T) {
	t.Parallel()
	for _, law := range bothLaws {
		t.Run(lawName(law), func(t *testing.T) {
			smallest := 8
			if law == LawAlaw {
				smallest = 16
			}
			for x := math.MinInt16; x <= math.MaxInt16; x++ {
				code := law.Encode(nil, []int16{int16(x)})[0]
				got := int(law.Decode(nil, []byte{code})[0])
				magnitude := max(x, -x)
				if magnitude > smallest && (got < 0) != (x < 0) {
					t.Errorf("%d decoded to %d: wrong sign", x, got)
				}
				want, step := min(magnitude, muClip), quantStep(law, code)
				if diff := max(got, -got) - want; max(diff, -diff) > step {
					t.Errorf("%d encoded to %#02x, decoded to %d: more than a step (%d) from %d",
						x, code, got, step, want)
				}
			}
		})
	}
}

// x and -x differ only in the sign bit, and -32768, which has no positive
// counterpart, encodes as -32767: the law's largest negative code.
func TestEncodingIsSymmetricUpToFullScale(t *testing.T) {
	t.Parallel()
	for law, largestNegative := range map[Law]byte{LawMu: 0x00, LawAlaw: 0x2A} {
		for x := 1; x <= math.MaxInt16; x++ {
			codes := law.Encode(nil, []int16{int16(x), int16(-x)})
			if codes[0]^codes[1] != 0x80 {
				t.Fatalf("%s: %d encodes to %#02x and %d to %#02x", lawName(law), x, codes[0], -x, codes[1])
			}
		}
		codes := law.Encode(nil, []int16{math.MinInt16, -math.MaxInt16})
		if codes[0] != codes[1] || codes[0] != largestNegative {
			t.Errorf("%s: -32768 encodes to %#02x and -32767 to %#02x, want %#02x for both",
				lawName(law), codes[0], codes[1], largestNegative)
		}
	}
}

// The downlink path: loud 24 kHz audio makes the filter overshoot and saturate
// at -32768, which must not come out of the encoder as a dropout to near zero.
func TestFullScaleThroughTheConverterHasNoDropout(t *testing.T) {
	t.Parallel()
	const samples = 2400 // 100 ms at 24 kHz
	signal := func(hz float64, shape func(phase float64) float64) []int16 {
		out := make([]int16, samples)
		for i := range out {
			// Half a sample of offset keeps the sine off its zero crossings.
			out[i] = clamp16(shape(math.Sin(2 * math.Pi * hz * (float64(i) + 0.5) / RateProviderOut)))
		}
		return out
	}
	signals := map[string][]int16{
		"full-scale square wave": signal(300, func(p float64) float64 {
			if p < 0 {
				return math.MinInt16
			}
			return math.MaxInt16
		}),
		"clipped 1 kHz tone": signal(1000, func(p float64) float64 { return 65536 * p }),
	}

	for _, law := range bothLaws {
		for name, in := range signals {
			t.Run(fmt.Sprintf("%s/%s", lawName(law), name), func(t *testing.T) {
				c, err := NewConverter(PCM16Format(RateProviderOut), G711Format(law))
				if err != nil {
					t.Fatal(err)
				}
				decoded := law.Decode(nil, c.Convert(nil, PCM16ToBytes(nil, in)))
				// The same filter without the law says where the half-cycles are.
				linear := NewDownsampler(RateProviderOut/RateTelephone, 32).Process(nil, in)
				if len(decoded) != len(linear) {
					t.Fatalf("%d decoded samples for %d linear ones", len(decoded), len(linear))
				}

				fullScale := 0
				// Skip the filter's start-up.
				for start := 40; start < len(linear); start++ {
					if linear[start] >= 0 || linear[start-1] < 0 {
						continue
					}
					end := start
					for end < len(linear) && linear[end] < 0 {
						end++
					}
					// The median is the linear one: where the dropout takes
					// most of a half-cycle, the decoded median is near zero too.
					sorted := slices.Sorted(slices.Values(linear[start:end]))
					median := sorted[len(sorted)/2]
					// The first and last sample sit on the transition, where
					// the signal is legitimately near zero.
					for i := start + 1; i < end-1; i++ {
						if linear[i] == math.MinInt16 {
							fullScale++
						}
						if decoded[i] > median/2 {
							t.Errorf("sample %d (linear %d) decoded to %d in a half-cycle with median %d",
								i, linear[i], decoded[i], median)
						}
					}
				}
				if fullScale == 0 {
					t.Fatal("the signal never reached -32768 inside a half-cycle: the test proves nothing")
				}
			})
		}
	}
}

// PCMU <-> PCMA transcoding never encodes -32768, so the tables built through
// the encoders are the same bytes as before #796.
func TestTranscodingTablesAreUnchanged(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		table *[256]byte
		want  string
	}{
		{"PCMU to PCMA", &muToAlaw, "7f4d2a54c438aa29037d308f8d91db9be5a9c6e4d14259d047964b411ad9d6ac"},
		{"PCMA to PCMU", &alawToMu, "29fe089f9333915612c7283f92586f175e6e9ff5819768e9545c11c87e5bea54"},
	} {
		if got := fmt.Sprintf("%x", sha256.Sum256(tt.table[:])); got != tt.want {
			t.Errorf("%s: sha256 %s, want %s", tt.name, got, tt.want)
		}
	}
}
