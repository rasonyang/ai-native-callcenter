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

// The server frames below are the ones recorded on gemini-4-live on
// 2026-12-03 (synthetic test content only), verbatim apart from audio the
// recording replaced by its size, which is made up here. A resumption handle
// is a placeholder. Frames marked "hand-written" are edge cases no recording
// holds.

// recordedUsage is the usage of a turn that ended normally.
const recordedUsage = `{"promptTokenCount":116,"responseTokenCount":124,"totalTokenCount":240,` +
	`"promptTokensDetails":[{"modality":"TEXT","tokenCount":91}],` +
	`"responseTokensDetails":[{"modality":"AUDIO","tokenCount":124}],"thoughtsTokenCount":63}`

// recordedInterruptedUsage is the usage of an interrupted turn: no response
// details.
const recordedInterruptedUsage = `{"promptTokenCount":452,"responseTokenCount":16,"totalTokenCount":468,` +
	`"promptTokensDetails":[{"modality":"TEXT","tokenCount":225},{"modality":"AUDIO","tokenCount":92}],` +
	`"thoughtsTokenCount":32}`

const (
	recordedToolCall = `{"toolCall":{"functionCalls":[{"name":"lookup_order","args":{"order_id":"A-1001"},` +
		`"id":"fc_14711140933498302035"}]}}`
	recordedToolCallCancellation = `{"toolCallCancellation":{"ids":["fc_17653030524851538553"]}}`
	recordedActivityStart        = `{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"1.160s"}}`
	recordedActivityEnd          = `{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"17.600s"}}`
	recordedInterrupted          = `{"serverContent":{"interrupted":true}}`
	recordedGenerationComplete   = `{"serverContent":{"generationComplete":true}}`
	// recordedFirstAudio is the first part of a turn: often one sample (2 bytes).
	recordedFirstAudio = `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000",` +
		`"data":"AAA="}}],"role":"model"},"outputTranscription":{"text":"Order A-1001 "}}}`
	recordedTextlessTranscription = `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{` +
		`"mimeType":"audio/pcm;rate=24000","data":"AQIDBA=="}}],"role":"model"},"outputTranscription":{}}}`
	recordedInputTranscription = `{"serverContent":{"inputTranscription":{"text":` +
		`"Hello, can you hear me? Please tell me what day comes after Monday."}}}`
)

func TestSetupMatchesTheAcceptedShape(t *testing.T) {
	got, err := buildSetup(setupParams{Instructions: "You are a test assistant. Answer in one short sentence."})
	if err != nil {
		t.Fatal(err)
	}
	// The smallest setup the service accepted (key order aside, which JSON
	// does not carry).
	want := `{"setup":{"model":"models/gemini-4-live","generationConfig":{"responseModalities":["AUDIO"]},` +
		`"systemInstruction":{"parts":[{"text":"You are a test assistant. Answer in one short sentence."}]},` +
		`"inputAudioTranscription":{},"outputAudioTranscription":{}}}`
	assertJSONEqual(t, string(got), want)
}

// The first client frame of the S1 recording: the Kore voice and two BLOCKING
// tools, accepted. The recording prints keys sorted; the struct order differs,
// so the comparison is structural.
func TestSetupWithVoiceAndTwoToolsIsTheRecordedFrame(t *testing.T) {
	got, err := buildSetup(setupParams{
		Instructions: "You are a test assistant for a synthetic shop. Answer in one short sentence. " +
			"When asked about an order, always call lookup_order. " +
			"When asked about a warranty, call check_warranty if you have it.",
		Voice: "Kore",
		Tools: []provider.ToolSpec{
			{Name: "lookup_order", Description: "Look up the status of a synthetic shop order.",
				Parameters: json.RawMessage(`{"type":"object","properties":{"order_id":{"type":"string",` +
					`"description":"The order id, like A-1001."}},"required":["order_id"]}`)},
			{Name: "transfer_to_agent", Description: "Transfer the caller to a human agent.",
				Parameters: json.RawMessage(`{"type":"object","properties":{"reason":{"type":"string",` +
					`"description":"Why the caller is transferred."}},"required":["reason"]}`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"setup":{"generationConfig":{"responseModalities":["AUDIO"],"speechConfig":{"voiceConfig":` +
		`{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}},"inputAudioTranscription":{},` +
		`"model":"models/gemini-4-live","outputAudioTranscription":{},` +
		`"systemInstruction":{"parts":[{"text":"You are a test assistant for a synthetic shop. Answer in one short sentence. ` +
		`When asked about an order, always call lookup_order. When asked about a warranty, call check_warranty if you have it."}]},` +
		`"tools":[{"functionDeclarations":[{"behavior":"BLOCKING","description":"Look up the status of a synthetic shop order.",` +
		`"name":"lookup_order","parameters":{"properties":{"order_id":{"description":"The order id, like A-1001.","type":"STRING"}},` +
		`"required":["order_id"],"type":"OBJECT"}},{"behavior":"BLOCKING","description":"Transfer the caller to a human agent.",` +
		`"name":"transfer_to_agent","parameters":{"properties":{"reason":{"description":"Why the caller is transferred.",` +
		`"type":"STRING"}},"required":["reason"],"type":"OBJECT"}}]}]}}`
	assertJSONEqual(t, string(got), want)
}

func TestSetupByteExactWithAToollessToolAndVoice(t *testing.T) {
	got, err := buildSetup(setupParams{Instructions: "Be brief.", Voice: "Kore",
		Tools: []provider.ToolSpec{{Name: "hangup"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"setup":{"model":"models/gemini-4-live","generationConfig":{"responseModalities":["AUDIO"],` +
		`"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}},` +
		`"systemInstruction":{"parts":[{"text":"Be brief."}]},` +
		`"tools":[{"functionDeclarations":[{"name":"hangup","behavior":"BLOCKING"}]}],` +
		`"inputAudioTranscription":{},"outputAudioTranscription":{}}}`
	if string(got) != want {
		t.Errorf("setup\n got: %s\nwant: %s", got, want)
	}
}

func TestSetupLanguageCodesAreOptional(t *testing.T) {
	with, _ := buildSetup(setupParams{Instructions: "x", LanguageCodes: []string{"cmn-CN"}})
	wantWith := `{"setup":{"model":"models/gemini-4-live","generationConfig":{"responseModalities":["AUDIO"]},` +
		`"systemInstruction":{"parts":[{"text":"x"}]},` +
		`"inputAudioTranscription":{"languageCodes":["cmn-CN"]},"outputAudioTranscription":{}}}`
	if string(with) != wantWith {
		t.Errorf("with codes\n got: %s\nwant: %s", with, wantWith)
	}
	for _, none := range [][]string{nil, {}} {
		got, _ := buildSetup(setupParams{Instructions: "x", LanguageCodes: none})
		if strings.Contains(string(got), "languageCodes") ||
			!strings.Contains(string(got), `"inputAudioTranscription":{}`) {
			t.Errorf("no codes still wrote the field: %s", got)
		}
	}
}

func TestSetupTemperatureIsSentOnlyWhenGiven(t *testing.T) {
	temperature := 0.3
	with, _ := buildSetup(setupParams{Instructions: "x", Temperature: &temperature})
	wantWith := `{"setup":{"model":"models/gemini-4-live","generationConfig":{"responseModalities":["AUDIO"],` +
		`"temperature":0.3},"systemInstruction":{"parts":[{"text":"x"}]},` +
		`"inputAudioTranscription":{},"outputAudioTranscription":{}}}`
	if string(with) != wantWith {
		t.Errorf("with temperature\n got: %s\nwant: %s", with, wantWith)
	}
	zero := 0.0
	atZero, _ := buildSetup(setupParams{Instructions: "x", Temperature: &zero})
	if !strings.Contains(string(atZero), `"temperature":0`) {
		t.Errorf("a temperature of 0 was dropped: %s", atZero)
	}
	without, _ := buildSetup(setupParams{Instructions: "x"})
	if strings.Contains(string(without), "temperature") {
		t.Errorf("no temperature still wrote the field: %s", without)
	}
}

func TestSetupSilenceDurationWritesTheActivityConfig(t *testing.T) {
	with, _ := buildSetup(setupParams{Instructions: "x", SilenceDurationMs: 500})
	wantWith := `{"setup":{"model":"models/gemini-4-live","generationConfig":{"responseModalities":["AUDIO"]},` +
		`"systemInstruction":{"parts":[{"text":"x"}]},` +
		`"realtimeInputConfig":{"automaticActivityDetection":{"disabled":false,"silenceDurationMs":500},` +
		`"activityHandling":"START_OF_ACTIVITY_INTERRUPTS"},` +
		`"inputAudioTranscription":{},"outputAudioTranscription":{}}}`
	if string(with) != wantWith {
		t.Errorf("with silence\n got: %s\nwant: %s", with, wantWith)
	}
	without, _ := buildSetup(setupParams{Instructions: "x"})
	if strings.Contains(string(without), "realtimeInputConfig") || strings.Contains(string(without), "activityHandling") {
		t.Errorf("no silence duration still wrote realtimeInputConfig: %s", without)
	}
}

func TestSetupCarriesNoneOfTheUnmeasuredFields(t *testing.T) {
	got, _ := buildSetup(setupParams{Instructions: "x", Voice: "Kore", Tools: []provider.ToolSpec{{Name: "t"}},
		LanguageCodes: []string{"cmn-CN"}, SilenceDurationMs: 500})
	for _, field := range []string{"thinkingConfig", "sessionResumption", "contextWindowCompression", "proactivity"} {
		if strings.Contains(string(got), field) {
			t.Errorf("setup carries %q, which no gemini-4-live probe accepted", field)
		}
	}
}

func TestTranscriptionLanguageCodes(t *testing.T) {
	cases := map[string][]string{
		"zh": {"cmn-CN"}, "zh-CN": {"cmn-CN"}, "ZH_cn": {"cmn-CN"}, " zh ": {"cmn-CN"},
		"en": nil, "en-US": nil, "fr": nil, "": nil,
	}
	for language, want := range cases {
		if got := transcriptionLanguageCodes(language); !reflect.DeepEqual(got, want) {
			t.Errorf("%q -> %v, want %v", language, got, want)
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

func TestOpeningTurnIsAnEnglishOrChineseCue(t *testing.T) {
	for language, want := range map[string]string{
		"en": `{"clientContent":{"turns":[{"role":"user","parts":[{"text":"(The call has connected. Greet the caller as instructed.)"}]}],"turnComplete":true}}`,
		"zh": `{"clientContent":{"turns":[{"role":"user","parts":[{"text":"（电话已接通，请按照你的指示开始问候来电者。）"}]}],"turnComplete":true}}`,
		"":   `{"clientContent":{"turns":[{"role":"user","parts":[{"text":"(The call has connected. Greet the caller as instructed.)"}]}],"turnComplete":true}}`,
	} {
		got, err := buildOpeningTurn(language)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("opening turn for %q\n got: %s\nwant: %s", language, got, want)
		}
	}
}

func TestRecordedToolResponseIsByteExact(t *testing.T) {
	got, err := buildToolResponse([]toolResult{
		{ID: "fc_14711140933498302035", Name: "lookup_order", Output: `{"eta_days":2,"status":"shipped"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"toolResponse":{"functionResponses":[{"id":"fc_14711140933498302035","name":"lookup_order",` +
		`"response":{"output":{"eta_days":2,"status":"shipped"}}}]}}`
	if string(got) != want {
		t.Errorf("tool response\n got: %s\nwant: %s", got, want)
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

func TestCombinedContextUpdateCarriesBothFields(t *testing.T) {
	got, err := buildContextUpdate("Phase three.", []provider.ToolSpec{{Name: "check_warranty",
		Description: "Check the warranty of a synthetic product by serial number.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"serial":{"type":"string"}}}`)}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"contextUpdate":{"systemInstruction":{"parts":[{"text":"Phase three."}]},` +
		`"tools":{"tools":[{"functionDeclarations":[{"name":"check_warranty",` +
		`"description":"Check the warranty of a synthetic product by serial number.",` +
		`"parameters":{"properties":{"serial":{"type":"STRING"}},"type":"OBJECT"},"behavior":"BLOCKING"}]}]}}}`
	if string(got) != want {
		t.Errorf("combined update\n got: %s\nwant: %s", got, want)
	}
	none, _ := buildContextUpdate("Phase four.", nil)
	if want := `{"contextUpdate":{"systemInstruction":{"parts":[{"text":"Phase four."}]},"tools":{"tools":[]}}}`; string(none) != want {
		t.Errorf("combined update without tools\n got: %s\nwant: %s", none, want)
	}
}

// The builders cannot express a field the service refuses in contextUpdate:
// whatever they produce holds only the accepted keys.
func TestContextUpdateHoldsOnlyAnAcceptedField(t *testing.T) {
	instruction, _ := buildInstructionUpdate("x")
	tools, _ := buildToolsUpdate([]provider.ToolSpec{{Name: "t"}})
	both, _ := buildContextUpdate("x", []provider.ToolSpec{{Name: "t"}})
	for _, frame := range [][]byte{instruction, tools, both} {
		var top map[string]map[string]json.RawMessage
		if err := json.Unmarshal(frame, &top); err != nil {
			t.Fatal(err)
		}
		if len(top) != 1 || top["contextUpdate"] == nil || len(top["contextUpdate"]) == 0 ||
			len(top["contextUpdate"]) > 2 {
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

func TestRecordedFirstAudioPartIsOneSample(t *testing.T) {
	m := mustDecode(t, recordedFirstAudio)
	if len(m.Audio) != 1 || m.OutputText != "Order A-1001 " {
		t.Fatalf("%+v", m)
	}
	pcm, err := m.Audio[0].AppendPCM(nil)
	if err != nil || len(pcm) != 2 {
		t.Errorf("pcm = % x, %v", pcm, err)
	}
}

func TestATextlessOutputTranscriptionKeepsItsAudio(t *testing.T) {
	m := mustDecode(t, recordedTextlessTranscription)
	if len(m.Audio) != 1 || m.OutputText != "" {
		t.Errorf("%+v", m)
	}
}

func TestDecodeAudioWithTranscription(t *testing.T) {
	// hand-written: real audio bytes, which the recording replaced by a size.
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
	m := mustDecode(t, recordedInputTranscription)
	if m.InputText != "Hello, can you hear me? Please tell me what day comes after Monday." || m.OutputText != "" {
		t.Errorf("%+v", m)
	}
}

func TestGenerationCompleteThenTurnCompleteWithUsage(t *testing.T) {
	m := mustDecode(t, recordedGenerationComplete)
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
		want := usage{PromptTokenCount: 116, ResponseTokenCount: 124, ThoughtsTokenCount: 63, TotalTokenCount: 240}
		if *m.Usage != want {
			t.Errorf("usage = %+v", *m.Usage)
		}
		if m.Usage.TotalTokenCount != m.Usage.PromptTokenCount+m.Usage.ResponseTokenCount {
			t.Errorf("the total is prompt plus response, thoughts not included: %+v", *m.Usage)
		}
	}
}

func TestUsageOfAnInterruptedTurnAndOneWithoutThoughts(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"turnComplete":true},"usageMetadata":`+recordedInterruptedUsage+`}`)
	want := usage{PromptTokenCount: 452, ResponseTokenCount: 16, ThoughtsTokenCount: 32, TotalTokenCount: 468}
	if m.Usage == nil || *m.Usage != want || !m.IsTurnComplete || m.IsGenerationComplete {
		t.Errorf("%+v", m)
	}
	// hand-written: the thoughts count is sometimes absent.
	m = mustDecode(t, `{"usageMetadata":{"promptTokenCount":10,"responseTokenCount":5,"totalTokenCount":15}}`)
	if m.Usage == nil || m.Usage.ThoughtsTokenCount != 0 || m.Usage.TotalTokenCount != 15 {
		t.Errorf("%+v", m)
	}
}

func TestInterruptedWithNoModelTurn(t *testing.T) {
	m := mustDecode(t, recordedInterrupted)
	if !m.Interrupted || len(m.Audio) != 0 || m.IsTurnComplete || m.IsGenerationComplete {
		t.Errorf("%+v", m)
	}
}

// hand-written: a frame carrying several keys.
func TestAFrameWithSeveralKeys(t *testing.T) {
	m := mustDecode(t, `{"serverContent":{"interrupted":true,"inputTranscription":{"text":"wait"}},`+
		`"usageMetadata":`+recordedUsage+`,"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"2s"},"mystery":1}`)
	if !m.Interrupted || m.InputText != "wait" || m.Usage == nil || m.VoiceActivity == nil ||
		!reflect.DeepEqual(m.Unknown, []string{"mystery"}) {
		t.Errorf("%+v", m)
	}
}

func TestRecordedToolCall(t *testing.T) {
	m := mustDecode(t, recordedToolCall)
	if len(m.ToolCalls) != 1 {
		t.Fatalf("%+v", m)
	}
	call := m.ToolCalls[0]
	if call.ID != "fc_14711140933498302035" || call.Name != "lookup_order" || string(call.Args) != `{"order_id":"A-1001"}` {
		t.Errorf("%+v", call)
	}
}

// hand-written: the decoder keeps a list, though a turn's calls arrive one per
// frame.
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

func TestRecordedToolCallCancellation(t *testing.T) {
	m := mustDecode(t, recordedToolCallCancellation)
	if !reflect.DeepEqual(m.CancelledCallIDs, []string{"fc_17653030524851538553"}) || m.IsEmpty() {
		t.Errorf("%+v", m)
	}
}

// hand-written: several ids.
func TestToolCallCancellationWithSeveralIDs(t *testing.T) {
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

func TestVoiceActivityIsTyped(t *testing.T) {
	cases := []struct {
		name, frame string
		want        voiceActivity
	}{
		{"recorded start", recordedActivityStart, voiceActivity{Kind: activityStart, AudioOffset: 1160 * time.Millisecond}},
		{"recorded end", recordedActivityEnd, voiceActivity{Kind: activityEnd, AudioOffset: 17600 * time.Millisecond}},
		// hand-written edge cases.
		{"an unknown type", `{"voiceActivity":{"type":"ACTIVITY_PAUSE","audioOffset":"3.500s"}}`,
			voiceActivity{Kind: activityUnknown, AudioOffset: 3500 * time.Millisecond}},
		{"no type", `{"voiceActivity":{"audioOffset":"1s"}}`, voiceActivity{Kind: activityUnknown, AudioOffset: time.Second}},
		{"no offset", `{"voiceActivity":{"type":"ACTIVITY_END"}}`, voiceActivity{Kind: activityEnd}},
		{"an unparsable offset", `{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"soon"}}`,
			voiceActivity{Kind: activityStart}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := mustDecode(t, c.frame)
			if m.VoiceActivity == nil || *m.VoiceActivity != c.want || m.IsEmpty() || len(m.Unknown) != 0 {
				t.Errorf("%+v, want %+v", m, c.want)
			}
		})
	}
	if _, err := decodeServerFrame([]byte(`{"voiceActivity":"start"}`)); err == nil {
		t.Error("a voiceActivity that is not an object decoded without an error")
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

// The ends of an interrupted turn as recorded: the cancellation, the flag, then
// the turn's end with usage and no generationComplete in between.
func TestDecodeRecordedInterruptedTurn(t *testing.T) {
	frames := []string{recordedToolCallCancellation, recordedInterrupted,
		`{"serverContent":{"turnComplete":true},"usageMetadata":` + recordedInterruptedUsage + `}`}
	var interrupted, generation, complete bool
	for _, frame := range frames {
		m := mustDecode(t, frame)
		interrupted = interrupted || m.Interrupted
		generation = generation || m.IsGenerationComplete
		complete = complete || m.IsTurnComplete
	}
	if !interrupted || generation || !complete {
		t.Errorf("interrupted=%v generationComplete=%v turnComplete=%v", interrupted, generation, complete)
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
