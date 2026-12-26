// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"bytes"
	"encoding/base64"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// outcome is a decoded frame with its audio resolved, so the two decoders can
// be compared although the fast one holds PCM and the general one base64.
type outcome struct {
	failed string
	msg    message
	audio  [][]byte
	errs   []bool
}

func resolve(m message, err error) outcome {
	if err != nil {
		return outcome{failed: err.Error()}
	}
	out := outcome{}
	for i := range m.Audio {
		pcm, perr := m.Audio[i].AppendPCM(nil)
		out.audio = append(out.audio, bytes.Clone(pcm))
		out.errs = append(out.errs, perr != nil)
		m.Audio[i] = audioPart{MimeType: m.Audio[i].MimeType}
	}
	slices.Sort(m.Unknown) // the general decoder lists them in map order
	out.msg = m
	return out
}

func differentialFrames() []string {
	pcm := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	b64 := base64.StdEncoding.EncodeToString(pcm)
	part := func(data string) string {
		return `{"inlineData":{"data":"` + data + `","mimeType":"audio/pcm;rate=24000"}}`
	}
	return []string{
		recordedFirstAudio, recordedTextlessTranscription, recordedInputTranscription,
		recordedInterrupted, recordedGenerationComplete, recordedToolCall, recordedActivityStart,
		recordedToolCallCancellation,
		`{}`, ``, `[]`, `null`, `{"serverContent":null}`, `{"serverContent":{}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `],"role":"model"},"outputTranscription":{"text":"is one."}}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `,` + part("AQI=") + `]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `,{"text":"a thought"},` + part("AwQ=") + `]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part("") + `]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[{}]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[]}}}`,
		`{"serverContent":{"modelTurn":null,"turnComplete":true}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part("!!notbase64") + `]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part("AQI") + `]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AQI=","mimeType":"audio/pcm;rate=16000"}}]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AQI="}}]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]},"turnComplete":true,"generationComplete":false,"interrupted":true}}`,
		`{"serverContent":{"turnComplete":true},"usageMetadata":` + recordedUsage + `}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]}},"voiceActivity":{"type":"ACTIVITY_END"}}`,
		`{"serverContent":{"outputTranscription":{"text":"你好，世界"}}}`,
		`{"serverContent":{"outputTranscription":{"text":"say \"hi\" 你"}}}`,
		`{"serverContent":{"outputTranscription":{"text":"bad ` + "\xff" + `"}}}`,
		`{"serverContent":{"outputTranscription":{"text":"a","text":"b"}}}`,
		`{"serverContent":{"inputTranscription":{"text":"a"},"inputTranscription":{"text":"b"}}}`,
		`{"ServerContent":{"turnComplete":true}}`,
		`{"serverContent":{"TurnComplete":true}}`,
		`{"serverContent":{"turnComplete":true}} trailing`,
		`{"serverContent":{"turnComplete":true}}{}`,
		"{\n  \"serverContent\": {\n    \"modelTurn\": {\n      \"parts\": [\n        {\n          \"inlineData\": {\n" +
			"            \"data\": \"" + b64 + "\",\n            \"mimeType\": \"audio/pcm;rate=24000\"\n          }\n        }\n      ]\n    }\n  }\n}\n",
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]}},"serverContent":{"turnComplete":true}}`,
		`{"serverContent":{"newKey":1}}`,
		// Audio mixed with every turn flag, in either key order, and with words.
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]},"generationComplete":true}}`,
		`{"serverContent":{"generationComplete":true,"modelTurn":{"parts":[` + part(b64) + `]}}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]},"turnComplete":true},"usageMetadata":` + recordedUsage + `}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]},"interrupted":true,"outputTranscription":{"text":"Yes"}}}`,
		`{"serverContent":{"interrupted":true,"inputTranscription":{"text":"wait"},"outputTranscription":{}}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]},"generationComplete":true,"turnComplete":true,"interrupted":false}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]},"generationComplete":null}}`,
		`{"serverContent":{"modelTurn":{"parts":[` + part(b64) + `]},"turnComplete":1}}`,
		`{"serverContent":{"generationComplete":true,"turnComplete":true}}`,
	}
}

// The fast decoder answers only what it is sure of: for every frame it
// accepts, the message is the general decoder's, and for every other frame the
// outcome (message or error) is the general decoder's because it is the one
// that ran. Mutations of every fixture (a byte changed, inserted, removed, or
// the frame cut anywhere) must not make the two disagree.
func TestTheFastDecoderAgreesWithTheGeneralOne(t *testing.T) {
	check := func(frame []byte) (isFast bool) {
		t.Helper()
		want := resolve(decodeGeneralFrame(frame))
		got := resolve(decodeServerFrame(frame))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("decoders disagree on %q\n got: %+v\nwant: %+v", frame, got, want)
		}
		_, isFast = decodeFastFrame(frame)
		return isFast
	}

	fast := 0
	rng := rand.New(rand.NewSource(7))
	for _, fixture := range differentialFrames() {
		frame := []byte(fixture)
		if check(frame) {
			fast++
		}
		for cut := 0; cut < len(frame); cut++ {
			check(frame[:cut])
		}
		for n := 0; n < 400 && len(frame) > 0; n++ {
			mutated := bytes.Clone(frame)
			i := rng.Intn(len(mutated))
			switch rng.Intn(4) {
			case 0:
				mutated[i] = byte(rng.Intn(256))
			case 1:
				mutated = append(mutated[:i], mutated[i+1:]...)
			case 2:
				mutated = append(mutated[:i], append([]byte{" \n\t,:{}[]\"\\"[rng.Intn(10)]}, mutated[i:]...)...)
			default:
				j := rng.Intn(len(mutated))
				mutated[i], mutated[j] = mutated[j], mutated[i]
			}
			check(mutated)
		}
	}
	if fast < 8 {
		t.Errorf("only %d fixtures took the fast path; it no longer covers the common frame", fast)
	}
}

func TestTheCommonAudioFrameTakesTheFastPath(t *testing.T) {
	for _, frame := range []string{
		audioFrame(pcm(3, 960), "words"),
		audioFrame(pcm(3, 960), ""),
		recordedFirstAudio,
	} {
		if _, ok := decodeFastFrame([]byte(frame)); !ok {
			t.Errorf("not decoded fast: %s", frame)
		}
	}
}

//
// Odd sizes.
//

// A 24 kHz stream cut at arbitrary bytes across service frames (half a sample,
// a count that is no multiple of the factor of three) reaches the caller as the
// same G.711 as the stream sent whole, for both laws, and no chunk the client
// emits ends in half a sample.
func TestAudioSplitAtAnyByteReachesTheCallerUnchanged(t *testing.T) {
	const samples = 24000 / 5 // 200 ms
	tone := make([]int16, samples)
	for i := range tone {
		tone[i] = int16(9000 * math.Sin(2*math.Pi*1000*float64(i)/media.RateProviderOut))
	}
	stream := media.PCM16ToBytes(nil, tone)

	rng := rand.New(rand.NewSource(11))
	for _, law := range []media.Law{media.LawMu, media.LawAlaw} {
		t.Run(law.String(), func(t *testing.T) {
			whole, err := media.NewConverter(media.PCM16Format(media.RateProviderOut), media.G711Format(law))
			if err != nil {
				t.Fatal(err)
			}
			want := bytes.Clone(whole.Convert(nil, stream))

			f := newFakeLive(t, acceptSetup)
			session := startedSession(t, f)
			for rest := stream; len(rest) > 0; {
				n := min(1+rng.Intn(700), len(rest)) // odd and even, never a multiple by design
				f.send(audioFrame(rest[:n], ""))
				rest = rest[n:]
			}
			f.send(generationCompleteFrame)

			conv, _ := media.NewConverter(media.PCM16Format(media.RateProviderOut), media.G711Format(law))
			var got, raw []byte
			for _, event := range untilBarrier(t, f, session) {
				if event.Type != audio {
					continue
				}
				if len(event.Audio)%2 != 0 {
					t.Fatalf("an audio chunk of %d bytes ends in half a sample", len(event.Audio))
				}
				raw = append(raw, event.Audio...)
				got = append(got, conv.Convert(nil, event.Audio)...)
			}
			if !bytes.Equal(raw, stream) {
				t.Fatalf("the client emitted %d bytes that differ from the %d sent", len(raw), len(stream))
			}
			if !bytes.Equal(got, want) {
				t.Errorf("the caller's G.711 differs from the unsplit stream (%d vs %d bytes)", len(got), len(want))
			}
		})
	}
}

// A one-byte frame is no audio yet, and a half sample left over when a turn
// ends is not carried into the next turn.
func TestAHalfSampleIsHeldAndForgottenAtANewTurn(t *testing.T) {
	f := newFakeLive(t, acceptSetup)
	session := startedSession(t, f)

	f.send(audioFrame([]byte{9}, ""))
	f.send(audioFrame([]byte{1, 2}, ""))
	f.send(turnCompleteFrame)
	// The turn ended on a lone byte (9, 1 | 2 would be next): 1 is carried...
	f.send(audioFrame([]byte{7, 7}, ""))
	got := untilBarrier(t, f, session)

	var chunks [][]byte
	for _, event := range got {
		if event.Type == audio {
			chunks = append(chunks, event.Audio)
		}
	}
	// 9 waits; [9 1] goes out with 2 held; the turn ends; the next audio is
	// the tail of that turn and picks the held 2 up, as the stream is one.
	want := [][]byte{{9, 1}, {2, 7}}
	if !reflect.DeepEqual(chunks, want) {
		t.Errorf("chunks = %v, want %v", chunks, want)
	}
}

//
// Benchmarks.
//

func benchFrame(pcmBytes int) []byte {
	return []byte(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"` +
		base64.StdEncoding.EncodeToString(make([]byte, pcmBytes)) + `","mimeType":"audio/pcm;rate=24000"}}],"role":"model"},` +
		`"outputTranscription":{"text":"is one."}}}`)
}

// BenchmarkDecodeAudioServerContentGeneral is the general decoder on the same
// frame, to show what the fast one saves.
func BenchmarkDecodeAudioServerContentGeneral(b *testing.B) {
	frame := benchFrame(11520)
	b.ReportAllocs()
	b.SetBytes(int64(len(frame)))
	for i := 0; i < b.N; i++ {
		m, err := decodeGeneralFrame(frame)
		if err != nil {
			b.Fatal(err)
		}
		_, _ = m.Audio[0].AppendPCM(nil)
	}
}

// BenchmarkFrameToAudioPayload is the socket read's bytes to the payload of one
// AUDIO_DELTA event (decode, join the parts, keep whole samples), everything
// the client does for a frame short of the channel send.
func BenchmarkFrameToAudioPayload(b *testing.B) {
	frame := benchFrame(11520)
	s := &Session{}
	b.ReportAllocs()
	b.SetBytes(int64(len(frame)))
	var payload []byte
	for i := 0; i < b.N; i++ {
		m, err := decodeServerFrame(frame)
		if err != nil {
			b.Fatal(err)
		}
		var pcm []byte
		for _, part := range m.Audio {
			pcm, _ = part.AppendPCM(pcm)
		}
		payload = s.whole16(pcm)
	}
	if len(payload) != 11520 {
		b.Fatal(len(payload))
	}
	_ = provider.Event{Audio: payload}
}
