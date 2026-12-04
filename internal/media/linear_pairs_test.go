// SPDX-License-Identifier: Apache-2.0

package media

import (
	"bytes"
	"math"
	"math/rand"
	"slices"
	"testing"
)

// The pairs a provider that takes PCM16 at the telephone rate and answers at
// 24 kHz uses (the Gemini profile): G.711 at 8 kHz to PCM16 at 8 kHz (decode
// only, no resampling) and PCM16 at 24 kHz to G.711 at 8 kHz, both laws.

var bothLaws = []Law{LawMu, LawAlaw}

func lawName(l Law) string {
	if l == LawMu {
		return "PCMU"
	}
	return "PCMA"
}

func tone16(n, rate int, hz, amp float64) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * math.Sin(2*math.Pi*hz*float64(i)/float64(rate)))
	}
	return out
}

func rms(samples []int16) float64 {
	var sum float64
	for _, s := range samples {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// The decode is the law's own table: the same samples G.711 decode gives, at
// the same rate, two bytes each, little-endian.
func TestG711ToPCM16AtTheSameRateIsADecode(t *testing.T) {
	t.Parallel()
	for _, law := range bothLaws {
		t.Run(lawName(law), func(t *testing.T) {
			c, err := NewConverter(G711Format(law), PCM16Format(RateTelephone))
			if err != nil {
				t.Fatal(err)
			}
			if c.IsPassthrough() {
				t.Fatal("a decode reported as passthrough")
			}

			signals := map[string][]int16{
				"silence":    make([]int16, FrameSamples),
				"tone 1 kHz": tone16(FrameSamples, RateTelephone, 1000, 9000),
				"full scale": tone16(FrameSamples, RateTelephone, 1000, 32767),
			}
			for name, samples := range signals {
				encoded := law.Encode(nil, samples)
				want := PCM16ToBytes(nil, law.Decode(nil, encoded))
				got := c.Convert(nil, encoded)
				if !bytes.Equal(got, want) {
					t.Errorf("%s: decode differs from the law's table", name)
				}
				if len(got) != 2*FrameSamples {
					t.Errorf("%s: %d bytes for a 20 ms frame, want %d", name, len(got), 2*FrameSamples)
				}
				// Round trip: encode the decoded samples back and get the
				// same G.711 bytes (G.711 is idempotent on its own output).
				if back := law.Encode(nil, BytesToPCM16(nil, got)); !bytes.Equal(back, encoded) {
					t.Errorf("%s: decode then encode changed the G.711 bytes", name)
				}
			}

			// Accuracy: a 1 kHz tone survives at its level, within G.711's
			// companding error (about 3% at this level).
			samples := tone16(FrameSamples, RateTelephone, 1000, 9000)
			out := BytesToPCM16(nil, c.Convert(nil, law.Encode(nil, samples)))
			if r := rms(out) / rms(samples); r < 0.97 || r > 1.03 {
				t.Errorf("the tone came back at %.3f of its level", r)
			}
		})
	}
}

// Every one of the 256 codes decodes to its table value through the converter.
func TestEveryG711CodeDecodesThroughTheConverter(t *testing.T) {
	t.Parallel()
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	for _, law := range bothLaws {
		c, _ := NewConverter(G711Format(law), PCM16Format(RateTelephone))
		want := PCM16ToBytes(nil, law.Decode(nil, all))
		if got := c.Convert(nil, all); !bytes.Equal(got, want) {
			t.Errorf("%s: a code decodes differently through the converter", lawName(law))
		}
	}
}

// G.711 has no state: a stream cut anywhere decodes the same.
func TestG711DecodeCutAnywhereIsTheSameStream(t *testing.T) {
	t.Parallel()
	for _, law := range bothLaws {
		c, _ := NewConverter(G711Format(law), PCM16Format(RateTelephone))
		src := law.Encode(nil, tone16(800, RateTelephone, 700, 12000))
		want := slices.Clone(c.Convert(nil, src))
		var got []byte
		for rest := src; len(rest) > 0; {
			n := min(7, len(rest)) // not a frame multiple
			got = append(got, c.Convert(nil, rest[:n])...)
			rest = rest[n:]
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: a cut stream decodes differently", lawName(law))
		}
	}
	// An empty input is an empty output.
	c, _ := NewConverter(G711Format(LawMu), PCM16Format(RateTelephone))
	if got := c.Convert(make([]byte, 0, 4), nil); len(got) != 0 {
		t.Errorf("empty input produced %d bytes", len(got))
	}
}

func TestPCM16At24kToG711ByLaw(t *testing.T) {
	t.Parallel()
	for _, law := range bothLaws {
		t.Run(lawName(law), func(t *testing.T) {
			c, err := NewConverter(PCM16Format(RateProviderOut), G711Format(law))
			if err != nil {
				t.Fatal(err)
			}

			// Silence stays silence: every output byte decodes to (near) zero.
			quiet := c.Convert(nil, make([]byte, 480*2))
			if len(quiet) != FrameSamples {
				t.Fatalf("silence: %d bytes, want %d", len(quiet), FrameSamples)
			}
			for _, s := range law.Decode(nil, quiet) {
				if s < -8 || s > 8 {
					t.Fatalf("silence decoded to %d", s)
				}
			}

			// A 1 kHz tone keeps its level through filter, decimation and law.
			c.Reset()
			in := tone16(480*5, RateProviderOut, 1000, 9000)
			var out []byte
			for off := 0; off < len(in); off += 480 {
				out = append(out, c.Convert(nil, PCM16ToBytes(nil, in[off:off+480]))...)
			}
			if len(out) != FrameSamples*5 {
				t.Fatalf("tone: %d bytes, want %d", len(out), FrameSamples*5)
			}
			decoded := law.Decode(nil, out)
			if r := rms(decoded[FrameSamples:]) / rms(in[480:]); r < 0.93 || r > 1.07 {
				t.Errorf("the 1 kHz tone came out at %.3f of its level", r)
			}

			// A near-full-scale tone clips cleanly: no wrap-around to the
			// other sign. (Not 32767 itself: the filter's overshoot reaches
			// -32768, which the G.711 encoders turn into near silence, #796.)
			c.Reset()
			loud := tone16(480*3, RateProviderOut, 300, 30000)
			out = c.Convert(nil, PCM16ToBytes(nil, loud))
			peak := 0.0
			for i, s := range law.Decode(nil, out) {
				peak = math.Max(peak, math.Abs(float64(s)))
				// 300 Hz at 8 kHz is far below Nyquist: neighbours stay close.
				if i > 0 {
					prev := law.Decode(nil, out[i-1:i])[0]
					if math.Abs(float64(s)-float64(prev)) > 12000 {
						t.Fatalf("a jump of %d at sample %d: the filter overflowed", int(s)-int(prev), i)
					}
				}
			}
			if peak < 26000 {
				t.Errorf("full scale peaked at only %.0f", peak)
			}
		})
	}
}

// The service cuts its audio at any byte count. A converter fed an even number
// of bytes that is not a multiple of the decimation factor (3 samples) keeps
// its phase: the output is the same as for the stream whole. An odd byte count
// is the caller's to avoid (BytesToPCM16 drops the half sample): this pins
// that, and the Gemini client carries the odd byte itself.
func TestPCM16At24kSplitAnywhereIsTheSameStream(t *testing.T) {
	t.Parallel()
	in := PCM16ToBytes(nil, tone16(2400, RateProviderOut, 650, 11000))
	rng := rand.New(rand.NewSource(3))
	for _, law := range bothLaws {
		whole, _ := NewConverter(PCM16Format(RateProviderOut), G711Format(law))
		want := slices.Clone(whole.Convert(nil, in))
		if len(want) != 800 {
			t.Fatalf("whole: %d bytes", len(want))
		}

		c, _ := NewConverter(PCM16Format(RateProviderOut), G711Format(law))
		var got []byte
		for rest := in; len(rest) > 0; {
			n := min(2*(1+rng.Intn(400)), len(rest)) // whole samples, any count
			got = append(got, c.Convert(nil, rest[:n])...)
			rest = rest[n:]
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: a stream split at arbitrary sample counts differs from the whole (%d vs %d bytes)",
				lawName(law), len(got), len(want))
		}
	}

	// Documented limit: a trailing odd byte is dropped, not carried.
	c, _ := NewConverter(PCM16Format(RateProviderOut), G711Format(LawMu))
	odd := c.Convert(nil, in[:481])
	c.Reset()
	even := c.Convert(nil, in[:480])
	if !bytes.Equal(odd, even) {
		t.Error("an odd trailing byte changed the output; it should be ignored")
	}
}

func BenchmarkConvertG711ToPCM16Frame(b *testing.B) {
	for _, law := range bothLaws {
		b.Run(lawName(law), func(b *testing.B) {
			c, _ := NewConverter(G711Format(law), PCM16Format(RateTelephone))
			src := make([]byte, FrameSamples)
			dst := make([]byte, 0, FrameSamples*2)
			b.ReportAllocs()
			for b.Loop() {
				dst = c.Convert(dst, src)
			}
		})
	}
}

func BenchmarkConvertPCM16At24kToG711Frame(b *testing.B) {
	for _, law := range bothLaws {
		b.Run(lawName(law), func(b *testing.B) {
			c, _ := NewConverter(PCM16Format(RateProviderOut), G711Format(law))
			src := make([]byte, 480*2)
			dst := make([]byte, 0, FrameSamples)
			b.ReportAllocs()
			for b.Loop() {
				dst = c.Convert(dst, src)
			}
		})
	}
}
