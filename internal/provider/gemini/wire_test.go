// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// The frames below are the shapes recorded on gemini-4-live on 2026-12-03
// (synthetic test content only). The recording redacts audio bytes, so the
// base64 here is made up; a resumption handle is a placeholder.

const recordedUsage = `{"promptTokenCount":78,"promptTokensDetails":[{"modality":"TEXT","tokenCount":53}],` +
	`"responseTokenCount":42,"responseTokensDetails":[{"modality":"AUDIO","tokenCount":42}],` +
	`"thoughtsTokenCount":32,"totalTokenCount":120}`

func TestSetupMatchesTheAcceptedShape(t *testing.T) {
	got, err := buildSetup(setupParams{Instructions: "You are a test assistant. Answer in one short sentence."})
	if err != nil {
		t.Fatal(err)
	}
	// The setup the 2026-12-03 probe sent and the service accepted (key order
	// aside, which JSON does not carry).
	want := `{"setup":{"model":"models/gemini-4-live","generationConfig":{"responseModalities":["AUDIO"]},` +
		`"systemInstruction":{"parts":[{"text":"You are a test assistant. Answer in one short sentence."}]},` +
		`"inputAudioTranscription":{},"outputAudioTranscription":{}}}`
	assertJSONEqual(t, string(got), want)
}

func TestSetupWithVoiceAndTools(t *testing.T) {
	got, err := buildSetup(setupParams{
		Instructions: "Be brief.",
		Voice:        "Kore",
		Tools: []provider.ToolSpec{
			{Name: "transfer_to_agent", Description: "Hand the call over.",
				Parameters: json.RawMessage(`{"type":"object","properties":{"queue":{"type":"string"}},"required":["queue"]}`)},
			{Name: "hangup"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"setup":{"model":"models/gemini-4-live","generationConfig":{"responseModalities":["AUDIO"],` +
		`"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}},` +
		`"systemInstruction":{"parts":[{"text":"Be brief."}]},` +
		`"tools":[{"functionDeclarations":[` +
		`{"name":"transfer_to_agent","description":"Hand the call over.",` +
		`"parameters":{"properties":{"queue":{"type":"STRING"}},"required":["queue"],"type":"OBJECT"},"behavior":"BLOCKING"},` +
		`{"name":"hangup","behavior":"BLOCKING"}]}],` +
		`"inputAudioTranscription":{},"outputAudioTranscription":{}}}`
	if string(got) != want {
		t.Errorf("setup\n got: %s\nwant: %s", got, want)
	}
}

func TestSetupCarriesNoneOfTheUnmeasuredFields(t *testing.T) {
	got, _ := buildSetup(setupParams{Instructions: "x", Voice: "Kore", Tools: []provider.ToolSpec{{Name: "t"}}})
	for _, field := range []string{"languageCodes", "realtimeInputConfig", "temperature", "thinkingConfig",
		"sessionResumption", "contextWindowCompression", "proactivity", "activityHandling"} {
		if strings.Contains(string(got), field) {
			t.Errorf("setup carries %q, which no gemini-4-live probe accepted", field)
		}
	}
}

func TestAudioFrameIsByteExact(t *testing.T) {
	pcm := []byte{0x01, 0x00, 0xff, 0x7f, 0x00, 0x80}
	got := appendAudioFrame(nil, pcm)
	want := `{"realtimeInput":{"audio":{"data":"AQD/fwCA","mimeType":"audio/pcm;rate=8000"}}}`
	if string(got) != want {
		t.Errorf("audio frame\n got: %s\nwant: %s", got, want)
	}
	var back struct {
		RealtimeInput struct {
			Audio struct{ Data, MimeType string } `json:"audio"`
		} `json:"realtimeInput"`
	}
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatal(err)
	}
	if raw, _ := base64.StdEncoding.DecodeString(back.RealtimeInput.Audio.Data); string(raw) != string(pcm) {
		t.Errorf("round trip lost audio: % x", raw)
	}
}

func TestAudioFrameReusesTheCallersBuffer(t *testing.T) {
	pcm := make([]byte, 320)
	buf := appendAudioFrame(nil, pcm)
	again := appendAudioFrame(buf[:0], pcm)
	if &again[0] != &buf[0] {
		t.Error("a buffer with room was reallocated")
	}
	if string(again) != string(buf) {
		t.Error("the same audio produced different frames")
	}
}

func TestTextTurnIsByteExact(t *testing.T) {
	got, err := buildTextTurn(`Press "1" & wait`)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"clientContent":{"turns":[{"role":"user","parts":[{"text":"Press \"1\" ` + "\\" + `u0026 wait"}]}],"turnComplete":true}}`
	if string(got) != want {
		t.Errorf("text turn\n got: %s\nwant: %s", got, want)
	}
}

func TestToolResponseIsByteExact(t *testing.T) {
	got, err := buildToolResponse([]toolResult{
		{ID: "fc_1", Name: "lookup_balance", Output: `{"balance":"12.50"}`},
		{ID: "fc_2", Name: "close_queue", Output: "the queue is closed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"toolResponse":{"functionResponses":[` +
		`{"id":"fc_1","name":"lookup_balance","response":{"output":{"balance":"12.50"}}},` +
		`{"id":"fc_2","name":"close_queue","response":{"output":"the queue is closed"}}]}}`
	if string(got) != want {
		t.Errorf("tool response\n got: %s\nwant: %s", got, want)
	}
}

func TestInstructionUpdateIsByteExact(t *testing.T) {
	got, err := buildInstructionUpdate("Phase two: ask for the order number.")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"contextUpdate":{"systemInstruction":{"parts":[{"text":"Phase two: ask for the order number."}]}}}`
	if string(got) != want {
		t.Errorf("instruction update\n got: %s\nwant: %s", got, want)
	}
}

func TestToolsUpdateIsByteExact(t *testing.T) {
	got, err := buildToolsUpdate([]provider.ToolSpec{{Name: "transfer_to_agent", Description: "Hand over."}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"contextUpdate":{"tools":{"tools":[{"functionDeclarations":[` +
		`{"name":"transfer_to_agent","description":"Hand over.","behavior":"BLOCKING"}]}]}}}`
	if string(got) != want {
		t.Errorf("tools update\n got: %s\nwant: %s", got, want)
	}
}

func TestEmptyToolsUpdateRemovesEveryToolWithAnEmptyArray(t *testing.T) {
	got, err := buildToolsUpdate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"contextUpdate":{"tools":{"tools":[]}}}`; string(got) != want {
		t.Errorf("empty tools update\n got: %s\nwant: %s", got, want)
	}
}

// The builders cannot express a field the service refuses in contextUpdate:
// whatever they produce has exactly one of the two accepted keys.
func TestContextUpdateHoldsOnlyAnAcceptedField(t *testing.T) {
	instruction, _ := buildInstructionUpdate("x")
	tools, _ := buildToolsUpdate([]provider.ToolSpec{{Name: "t"}})
	for _, frame := range [][]byte{instruction, tools} {
		var top map[string]map[string]json.RawMessage
		if err := json.Unmarshal(frame, &top); err != nil {
			t.Fatal(err)
		}
		if len(top) != 1 || top["contextUpdate"] == nil || len(top["contextUpdate"]) != 1 {
			t.Fatalf("unexpected shape: %s", frame)
		}
		for key := range top["contextUpdate"] {
			if key != "systemInstruction" && key != "tools" {
				t.Errorf("contextUpdate carries %q", key)
			}
		}
	}
}

func TestSchemaTypesAreRewrittenForTheEnumAndNothingElseIs(t *testing.T) {
	cases := []struct{ name, from, want string }{
		{"nested objects and an enum",
			`{"type":"object","properties":{"queue":{"type":"string","description":"Which queue","enum":["support","sales"]},` +
				`"slots":{"type":"object","description":"Everything collected"}},"required":["queue"]}`,
			`{"properties":{"queue":{"description":"Which queue","enum":["support","sales"],"type":"STRING"},` +
				`"slots":{"description":"Everything collected","type":"OBJECT"}},"required":["queue"],"type":"OBJECT"}`},
		{"arrays carry their item schema",
			`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}}}}`,
			`{"properties":{"tags":{"items":{"type":"STRING"},"type":"ARRAY"}},"type":"OBJECT"}`},
		{"already upper case",
			`{"type":"OBJECT","properties":{"n":{"type":"INTEGER"}}}`,
			`{"properties":{"n":{"type":"INTEGER"}},"type":"OBJECT"}`},
		{"a nullable type",
			`{"type":["string","null"]}`, `{"type":"STRING"}`},
		{"a property named type is a name, not a keyword",
			`{"type":"object","properties":{"type":{"type":"string"}}}`,
			`{"properties":{"type":{"type":"STRING"}},"type":"OBJECT"}`},
		{"an unknown keyword is left for the service to refuse",
			`{"type":"object","additionalProperties":false,"title":"Args"}`,
			`{"additionalProperties":false,"title":"Args","type":"OBJECT"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := string(geminiSchema(json.RawMessage(c.from))); got != c.want {
				t.Errorf("got:  %s\nwant: %s", got, c.want)
			}
		})
	}
	if got := geminiSchema(nil); got != nil {
		t.Errorf("no schema produced %s", got)
	}
	if got := string(geminiSchema(json.RawMessage(`{not json`))); got != `{not json` {
		t.Errorf("an invalid schema was altered: %s", got)
	}
}

func TestConstantsAgreeWithTheProfile(t *testing.T) {
	profile := provider.GeminiProfile()
	if profile.Endpoint != defaultEndpoint {
		t.Errorf("profile endpoint %q != client default %q", profile.Endpoint, defaultEndpoint)
	}
	if profile.Model != model {
		t.Errorf("profile model %q != client model %q", profile.Model, model)
	}
	if profile.LinearInput.RateHz != inputRateHz || profile.LinearOutput.RateHz != outputRateHz {
		t.Errorf("profile rates %d/%d != %d/%d", profile.LinearInput.RateHz, profile.LinearOutput.RateHz, inputRateHz, outputRateHz)
	}
	if !profile.PinsModel || profile.AcceptsG711 || profile.RequiresTerminalAnnounce {
		t.Errorf("profile traits changed: %+v", profile)
	}
}

//
// Decoding.
//

func mustDecode(t *testing.T, frame string) message {
	t.Helper()
	m, err := decodeServerFrame([]byte(frame))
	if err != nil {
		t.Fatalf("decode %s: %v", frame, err)
	}
	return m
}

func TestDecodeSetupComplete(t *testing.T) {
	m := mustDecode(t, "{\n  \"setupComplete\": {}\n}\n")
	if !m.IsSetupComplete || len(m.Unknown) != 0 {
		t.Errorf("%+v", m)
	}
}

func TestDecodeResumptionUpdateIsIgnored(t *testing.T) {
	m := mustDecode(t, `{"sessionResumptionUpdate":{"newHandle":"HANDLE-PLACEHOLDER","resumable":true}}`)
	if !m.IsEmpty() {
		t.Errorf("a resumption update should decode to nothing: %+v", m)
	}
}

func TestEmptyFramesDecodeToNothing(t *testing.T) {
	for _, frame := range []string{`{}`, ` {} `, "{\n}\n", `{"serverContent":{}}`, `null`} {
		if m := mustDecode(t, frame); !m.IsEmpty() {
			t.Errorf("%q decoded to %+v", frame, m)
		}
	}
}

func TestUnknownKeyIsReportedNotRefused(t *testing.T) {
	m := mustDecode(t, `{"somethingNew":{"a":1},"setupComplete":{}}`)
	if !reflect.DeepEqual(m.Unknown, []string{"somethingNew"}) || !m.IsSetupComplete {
		t.Errorf("%+v", m)
	}
}

func TestDecodeAudioWithTranscription(t *testing.T) {
	pcm := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	frame := `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"` +
		base64.StdEncoding.EncodeToString(pcm) + `","mimeType":"audio/pcm;rate=24000"}}],"role":"model"},` +
		`"outputTranscription":{"text":"The number "}}}`
	m := mustDecode(t, frame)
	if len(m.Audio) != 1 || m.Audio[0].MimeType != "audio/pcm;rate=24000" || m.OutputText != "The number " {
		t.Fatalf("%+v", m)
	}
	got, err := m.Audio[0].AppendPCM(nil)
	if err != nil || string(got) != string(pcm) {
		t.Errorf("pcm = % x, %v", got, err)
	}
}

func TestSeveralAudioPartsInOneFrameAreAllKept(t *testing.T) {
	frame := `{"serverContent":{"modelTurn":{"parts":[` +
		`{"inlineData":{"data":"AQI=","mimeType":"audio/pcm;rate=24000"}},` +
		`{"text":"a thought, not audio"},` +
		`{"inlineData":{"data":"AwQ=","mimeType":"audio/pcm;rate=24000"}}]}}}`
	m := mustDecode(t, frame)
	if len(m.Audio) != 2 {
		t.Fatalf("audio parts = %d", len(m.Audio))
	}
	buf, _ := m.Audio[0].AppendPCM(nil)
	buf, _ = m.Audio[1].AppendPCM(buf)
	if string(buf) != "\x01\x02\x03\x04" {
		t.Errorf("pcm = % x", buf)
	}
}

func TestAnAudioPartWithBadBase64IsAPartErrorNotAFrameError(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"!!notbase64","mimeType":"audio/pcm;rate=24000"}}]}}}`)
	if len(m.Audio) != 1 {
		t.Fatalf("%+v", m)
	}
	prefix := []byte("keep")
	got, err := m.Audio[0].AppendPCM(prefix)
	if err == nil {
		t.Error("bad base64 decoded")
	}
	if string(got) != "keep" {
		t.Errorf("a failed decode changed the buffer: %q", got)
	}
}

func TestAnAudioPartWithUnpaddedOddLengthBase64IsAnError(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AQI","mimeType":"audio/pcm;rate=24000"}}]}}}`)
	if _, err := m.Audio[0].AppendPCM(nil); err == nil {
		t.Error("unpadded base64 decoded")
	}
}

func TestDecodeInputTranscription(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"inputTranscription":{"text":"hello there"}}}`)
	if m.InputText != "hello there" || m.OutputText != "" {
		t.Errorf("%+v", m)
	}
}

func TestGenerationCompleteThenTurnCompleteWithUsage(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"generationComplete":true}}`)
	if !m.IsGenerationComplete || m.IsTurnComplete {
		t.Errorf("%+v", m)
	}
	for _, order := range []string{
		`{"serverContent":{"turnComplete":true},"usageMetadata":` + recordedUsage + `}`,
		`{"usageMetadata":` + recordedUsage + `,"serverContent":{"turnComplete":true}}`,
	} {
		m = mustDecode(t, order)
		if !m.IsTurnComplete || m.Usage == nil {
			t.Fatalf("%s: %+v", order, m)
		}
		want := usage{PromptTokenCount: 78, ResponseTokenCount: 42, ThoughtsTokenCount: 32, TotalTokenCount: 120}
		if *m.Usage != want {
			t.Errorf("usage = %+v", *m.Usage)
		}
	}
}

func TestInterruptedWithNoModelTurn(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"interrupted":true}}`)
	if !m.Interrupted || len(m.Audio) != 0 || m.IsTurnComplete {
		t.Errorf("%+v", m)
	}
}

func TestAFrameWithSeveralKeys(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"interrupted":true,"inputTranscription":{"text":"wait"}},`+
		`"usageMetadata":`+recordedUsage+`,"voiceActivity":{"x":1},"mystery":1}`)
	if !m.Interrupted || m.InputText != "wait" || m.Usage == nil || m.VoiceActivity == nil ||
		!reflect.DeepEqual(m.Unknown, []string{"mystery"}) {
		t.Errorf("%+v", m)
	}
}

func TestToolCallWithTwoFunctionCalls(t *testing.T) {
	m := mustDecode(t, `{"toolCall":{"functionCalls":[`+
		`{"id":"fc_1","name":"lookup_balance","args":{"accountId":"42"}},`+
		`{"id":"fc_2","name":"hangup"}]}}`)
	if len(m.ToolCalls) != 2 {
		t.Fatalf("%+v", m)
	}
	if m.ToolCalls[0].ID != "fc_1" || m.ToolCalls[0].Name != "lookup_balance" ||
		string(m.ToolCalls[0].Args) != `{"accountId":"42"}` {
		t.Errorf("first call: %+v", m.ToolCalls[0])
	}
	if m.ToolCalls[1].ID != "fc_2" || len(m.ToolCalls[1].Args) != 0 {
		t.Errorf("second call: %+v", m.ToolCalls[1])
	}
}

func TestToolCallCancellation(t *testing.T) {
	m := mustDecode(t, `{"toolCallCancellation":{"ids":["fc_1","fc_2"]}}`)
	if !reflect.DeepEqual(m.CancelledCallIDs, []string{"fc_1", "fc_2"}) {
		t.Errorf("%+v", m)
	}
}

func TestGoAway(t *testing.T) {
	m := mustDecode(t, `{"goAway":{"timeLeft":"30s"}}`)
	if m.GoAway == nil || m.GoAway.Remaining() != 30*time.Second {
		t.Errorf("%+v", m)
	}
	var none *goAway
	if none.Remaining() != 0 || (&goAway{TimeLeft: "soon"}).Remaining() != 0 {
		t.Error("an absent or unparsable timeLeft is not zero")
	}
}

func TestVoiceActivityIsKeptRawUntilItsShapeIsKnown(t *testing.T) {
	m := mustDecode(t, `{"voiceActivity":{"anything":"here"}}`)
	if string(m.VoiceActivity) != `{"anything":"here"}` {
		t.Errorf("%s", m.VoiceActivity)
	}
}

func TestMalformedFramesAreErrors(t *testing.T) {
	for _, frame := range []string{``, `{`, `not json`, `[]`, `"text"`, `{"serverContent":"oops"}`,
		`{"toolCall":{"functionCalls":"no"}}`, `{"usageMetadata":[]}`} {
		if _, err := decodeServerFrame([]byte(frame)); err == nil {
			t.Errorf("%q decoded without an error", frame)
		}
	}
}

func TestDecodeRecordedSessionStart(t *testing.T) {
	keys := func(m message) []string {
		var out []string
		if m.IsSetupComplete {
			out = append(out, "setupComplete")
		}
		if m.IsTurnComplete {
			out = append(out, "turnComplete")
		}
		sort.Strings(out)
		return out
	}
	if got := keys(mustDecode(t, `{"setupComplete":{}}`)); !reflect.DeepEqual(got, []string{"setupComplete"}) {
		t.Errorf("%v", got)
	}
}

//
// Benchmarks: the encode of one 20 ms caller frame (160 samples at 8 kHz) and
// the decode of one audio serverContent frame (240 ms of 24 kHz audio, the
// recorded sizes are 4800 to 15360 bytes).
//

func BenchmarkEncodeAudioFrame20ms(b *testing.B) {
	pcm := make([]byte, 320)
	buf := make([]byte, 0, 1024)
	b.ReportAllocs()
	b.SetBytes(int64(len(pcm)))
	for i := 0; i < b.N; i++ {
		buf = appendAudioFrame(buf[:0], pcm)
	}
}

func BenchmarkDecodeAudioServerContent(b *testing.B) {
	pcm := make([]byte, 11520)
	frame := []byte(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"` +
		base64.StdEncoding.EncodeToString(pcm) + `","mimeType":"audio/pcm;rate=24000"}}],"role":"model"},` +
		`"outputTranscription":{"text":"is one."}}}`)
	out := make([]byte, 0, len(pcm))
	b.ReportAllocs()
	b.SetBytes(int64(len(frame)))
	for i := 0; i < b.N; i++ {
		m, err := decodeServerFrame(frame)
		if err != nil {
			b.Fatal(err)
		}
		out = out[:0]
		for _, part := range m.Audio {
			out, _ = part.AppendPCM(out)
		}
	}
}

func assertJSONEqual(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("got is not JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want is not JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("\n got: %s\nwant: %s", got, want)
	}
}
