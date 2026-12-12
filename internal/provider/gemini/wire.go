// SPDX-License-Identifier: Apache-2.0

// Package gemini is the client for Google's Gemini Live API, model
// gemini-4-live.
//
// It is a client of its own, not a Profile on provider.Realtime, because the
// protocol is a different one: Google documents no OpenAI Realtime compatible
// surface for Live. Frames are JSON objects keyed by their kind (setup,
// realtimeInput, clientContent, toolResponse, contextUpdate upstream;
// setupComplete, serverContent, toolCall and the rest downstream), audio is
// base64 inside them, and a turn ends twice. AGENTS.md ("Providers") says why a
// new protocol earns a client and what it may share with the other two:
// transport and audio plumbing, never a protocol event, decoder or dispatch.
//
// This file is the wire codec only: pure functions that build every client
// frame and decode every server frame. It owns no socket and no goroutine. What
// was measured on the wire, and what was not, is in the comments below and in
// the issue this client was built for (#793).
//
// What the call should know about this client that the VoiceSession contract
// does not say:
//
//   - A tool result for a call the service has already withdrawn (the caller
//     spoke over it, or a cue or a line of the application's own replaced its
//     turn, or the call was made in a turn that was fenced) is not sent and
//     SendToolResult returns nil, with one log line naming the tool. The tool
//     RAN: whatever it did to the world happened. The model never saw the
//     result. The service holds a BLOCKING call until the next turn from this
//     side or the next caller speech, when it cancels it; until then it is
//     silent on that turn.
//   - A line (SpeakText) is refused while a call waits for its result, unless it
//     ends the call (ErrLineOverToolCall), for the same reason.
//   - A flow with an opening line and tools is set up WITHOUT its tools and
//     instructions (a neutral one-line persona instead); both follow in one
//     contextUpdate when the opening turn is over (Session.releaseContext). A
//     model offered a tool its instructions tell it to call first never said the
//     line, and one given the flow's instructions greets in its own words.
//   - A turn ends at generationComplete, held up to a short bound for the
//     service's own end of it so that words that trail the audio are in the
//     final transcript; the turnComplete of a turn that already ended is
//     swallowed. A frame of words with no audio never opens a turn.
package gemini

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

const (
	// model is the conversation model this client speaks to, pinned here and
	// not taken from AICC_PROVIDER_MODEL (the profile sets PinsModel): what this
	// code knows how to hold a conversation with is this model's lifecycle,
	// including contextUpdate, which earlier models do not have.
	model = "gemini-4-live"
	// wireModel is the same name in the form the protocol asks for.
	wireModel = "models/" + model

	// defaultEndpoint is where the API lives when a deployment says nothing. It
	// repeats provider.GeminiProfile().Endpoint (this package may not be
	// imported by the profile); a test keeps the two equal.
	defaultEndpoint = "wss://generativelanguage.googleapis.com/ws/" +
		"google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

	// apiKeyHeader carries the credential. A ?key= query parameter would put
	// it into every URL this process logs; a header cannot be logged by
	// accident.
	apiKeyHeader = "x-goog-api-key"

	// behaviorBlocking keeps the turn open until the tool result arrives
	// (measured on gemini-4-live: without it the call arrives together with the
	// turn's end). It is on EVERY declaration, in setup and in contextUpdate.
	behaviorBlocking = "BLOCKING"

	// audioModality is the response modality: speech, with its text as the
	// output transcription.
	audioModality = "AUDIO"

	// inputRateHz is the rate of the caller audio sent up: audio/pcm;rate=8000
	// was accepted and transcribed; audio/pcmu, audio/x-mulaw and audio/pcma
	// are refused with close 1007 on the first frame.
	inputRateHz = 8000
	// outputRateHz is the rate of the audio that comes down, 16-bit linear
	// (audio/pcm;rate=24000).
	outputRateHz = 24000

	inputAudioMime = "audio/pcm;rate=8000"
)

//
// Upstream.
//

// setupParams is everything the session's one setup frame is built from. The
// voice, instructions and tools are fixed here for the call; the instructions
// and the tools can be replaced later by contextUpdate, nothing else can.
type setupParams struct {
	Instructions string
	// Voice is a prebuilt voice name; empty leaves the field out and the
	// service picks one.
	Voice string
	Tools []provider.ToolSpec
	// LanguageCodes are the transcriber's language hints (see
	// transcriptionLanguageCodes); none leaves the service's own detection.
	LanguageCodes []string
	// Temperature is sent only when the flow gave one.
	Temperature *float64
	// SilenceDurationMs is the quiet that ends an utterance. Zero leaves
	// realtimeInputConfig out altogether, the service's own defaults.
	SilenceDurationMs int
}

// transcriptionLanguageCodes maps the call's language (provider.SessionConfig
// .Language: "zh", "zh-CN", "en", ...) to the codes the input transcriber is
// told. Only Chinese is mapped, to "cmn-CN", the one code the service was
// recorded accepting for it; any other language, and an empty one, gets none,
// so the transcriber detects it, rather than a code nobody has tried.
func transcriptionLanguageCodes(language string) []string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(language)), "zh") {
		return []string{"cmn-CN"}
	}
	return nil
}

// setupFrame is the first frame and the only one of its kind.
type setupFrame struct {
	Setup setupBody `json:"setup"`
}

// setupBody is the configuration fixed at setup.
//
// Every field below was accepted by gemini-4-live in a recorded setup
// (2026-12-03): model, generationConfig (responseModalities, a prebuilt voice,
// temperature), systemInstruction, tools with behavior BLOCKING, the two
// transcription objects (the input one with languageCodes) and
// realtimeInputConfig (automaticActivityDetection.silenceDurationMs,
// activityHandling). NOT sent, for lack of a measurement: thinkingConfig,
// sessionResumption, contextWindowCompression, proactivity.
type setupBody struct {
	Model               string               `json:"model"`
	GenerationConfig    generationConfig     `json:"generationConfig"`
	SystemInstruction   *content             `json:"systemInstruction,omitempty"`
	Tools               []toolDeclarations   `json:"tools,omitempty"`
	RealtimeInputConfig *realtimeInputConfig `json:"realtimeInputConfig,omitempty"`
	InputTranscription  inputTranscription   `json:"inputAudioTranscription"`
	OutputTranscription emptyObject          `json:"outputAudioTranscription"`
}

// emptyObject is a field whose presence is the whole message.
type emptyObject struct{}

// inputTranscription turns the caller's transcript on; the language codes are
// optional.
type inputTranscription struct {
	LanguageCodes []string `json:"languageCodes,omitempty"`
}

// realtimeInputConfig is the service's voice activity detection: automatic
// detection stays on with the given silence, and speech over the model's
// audio interrupts it.
type realtimeInputConfig struct {
	AutomaticActivityDetection automaticActivityDetection `json:"automaticActivityDetection"`
	ActivityHandling           string                     `json:"activityHandling"`
}

type automaticActivityDetection struct {
	Disabled          bool `json:"disabled"`
	SilenceDurationMs int  `json:"silenceDurationMs"`
}

// activityInterrupts is the activity handling the client uses.
const activityInterrupts = "START_OF_ACTIVITY_INTERRUPTS"

type generationConfig struct {
	ResponseModalities []string      `json:"responseModalities"`
	SpeechConfig       *speechConfig `json:"speechConfig,omitempty"`
	Temperature        *float64      `json:"temperature,omitempty"`
}

type speechConfig struct {
	VoiceConfig voiceConfig `json:"voiceConfig"`
}

type voiceConfig struct {
	PrebuiltVoiceConfig prebuiltVoiceConfig `json:"prebuiltVoiceConfig"`
}

type prebuiltVoiceConfig struct {
	VoiceName string `json:"voiceName"`
}

// content is a turn, or the standing instructions. Only text parts are sent.
type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text string `json:"text"`
}

type toolDeclarations struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Behavior    string          `json:"behavior"`
}

// buildSetup renders the setup frame.
func buildSetup(params setupParams) ([]byte, error) {
	body := setupBody{
		Model:            wireModel,
		GenerationConfig: generationConfig{ResponseModalities: []string{audioModality}},
		Tools:            buildTools(params.Tools),
	}
	body.InputTranscription.LanguageCodes = params.LanguageCodes
	body.GenerationConfig.Temperature = params.Temperature
	if params.SilenceDurationMs > 0 {
		body.RealtimeInputConfig = &realtimeInputConfig{
			AutomaticActivityDetection: automaticActivityDetection{SilenceDurationMs: params.SilenceDurationMs},
			ActivityHandling:           activityInterrupts,
		}
	}
	if params.Voice != "" {
		body.GenerationConfig.SpeechConfig = &speechConfig{VoiceConfig: voiceConfig{
			PrebuiltVoiceConfig: prebuiltVoiceConfig{VoiceName: params.Voice}}}
	}
	if params.Instructions != "" {
		body.SystemInstruction = &content{Parts: []part{{Text: params.Instructions}}}
	}
	return marshalFrame(setupFrame{Setup: body})
}

// buildTools renders the flow's tools as function declarations. No tools is no
// field (setup) or an empty list (see buildToolsUpdate), never a declaration
// with nothing in it.
func buildTools(tools []provider.ToolSpec) []toolDeclarations {
	if len(tools) == 0 {
		return nil
	}
	declarations := make([]functionDeclaration, 0, len(tools))
	for _, tool := range tools {
		declarations = append(declarations, functionDeclaration{
			Name:        tool.Name,
			Description: tool.Description,
			Parameters:  geminiSchema(tool.Parameters),
			Behavior:    behaviorBlocking,
		})
	}
	return []toolDeclarations{{FunctionDeclarations: declarations}}
}

// appendAudioFrame appends one realtimeInput audio frame carrying pcm (16-bit
// little-endian linear at inputRateHz) to dst and returns it. The JSON is
// written by hand around the base64 so that a caller reusing dst allocates
// nothing per 20 ms frame.
func appendAudioFrame(dst, pcm []byte) []byte {
	const prefix = `{"realtimeInput":{"audio":{"data":"`
	const suffix = `","mimeType":"` + inputAudioMime + `"}}}`
	dst = append(dst, prefix...)
	n := base64.StdEncoding.EncodedLen(len(pcm))
	start := len(dst)
	dst = growBy(dst, n)
	base64.StdEncoding.Encode(dst[start:], pcm)
	return append(dst, suffix...)
}

// growBy extends dst by n bytes, reallocating only when its capacity is short.
func growBy(dst []byte, n int) []byte {
	if cap(dst)-len(dst) >= n {
		return dst[:len(dst)+n]
	}
	grown := make([]byte, len(dst)+n, 2*cap(dst)+n)
	copy(grown, dst)
	return grown
}

type clientContentFrame struct {
	ClientContent clientContentBody `json:"clientContent"`
}

type clientContentBody struct {
	Turns        []content `json:"turns"`
	TurnComplete bool      `json:"turnComplete"`
}

// buildTextTurn renders a user turn from this side (a keypress, a cue, a line
// to say). With turnComplete it asks the model for an answer.
func buildTextTurn(text string) ([]byte, error) {
	return marshalFrame(clientContentFrame{ClientContent: clientContentBody{
		Turns:        []content{{Role: "user", Parts: []part{{Text: text}}}},
		TurnComplete: true,
	}})
}

// openingCue is the text turn that makes the model speak first when a flow has
// no line of its own: the call has connected, greet as instructed. It stands in
// for the empty turn (clientContent with no turns, complete) this client sent
// before. The service was measured on a direct route (2026-12-04) to answer
// that one unreliably: on a 141-byte instruction it sent nothing at all after
// it, not even an empty frame, in 6 of 8 sessions (1 of 3 with no tools
// either), and with a flow's own instruction and tools it sometimes opened
// with a tool call instead of a greeting. The same configurations with this
// cue were answered in 42 of 42 sessions (about 0.4 to 1.3 s to the first
// frame). The cue is words in the
// conversation, not a request for any particular sentence.
func openingCue(language string) string {
	if strings.HasPrefix(strings.ToLower(language), "zh") {
		return "（电话已接通，请按照你的指示开始问候来电者。）"
	}
	return "(The call has connected. Greet the caller as instructed.)"
}

// buildOpeningTurn renders the turn that makes the model speak first when the
// flow has no line: the cue as a user text turn.
func buildOpeningTurn(language string) ([]byte, error) {
	return buildTextTurn(openingCue(language))
}

// toolResult is one answer to one function call.
type toolResult struct {
	ID   string
	Name string
	// Output is the tool's result as the application produced it: JSON goes up
	// as the JSON value it is, anything else as a string.
	Output string
}

type toolResponseFrame struct {
	ToolResponse toolResponseBody `json:"toolResponse"`
}

type toolResponseBody struct {
	FunctionResponses []functionResponse `json:"functionResponses"`
}

type functionResponse struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Response functionOutput `json:"response"`
}

// functionOutput carries the result under "output", the key this API reads as
// the function's return value.
type functionOutput struct {
	Output json.RawMessage `json:"output"`
}

// buildToolResponse renders one toolResponse answering every call in results,
// in the order given.
func buildToolResponse(results []toolResult) ([]byte, error) {
	responses := make([]functionResponse, 0, len(results))
	for _, result := range results {
		responses = append(responses, functionResponse{
			ID:       result.ID,
			Name:     result.Name,
			Response: functionOutput{Output: asJSONValue(result.Output)},
		})
	}
	return marshalFrame(toolResponseFrame{ToolResponse: toolResponseBody{FunctionResponses: responses}})
}

// asJSONValue is the output as JSON: itself when it already is a JSON value, a
// string otherwise, so a result that is prose is not sent as broken JSON.
func asJSONValue(output string) json.RawMessage {
	if json.Valid([]byte(output)) {
		return json.RawMessage(output)
	}
	quoted, _ := json.Marshal(output)
	return quoted
}

// contextUpdate replaces the system instruction and the tool list of an open
// session and starts no model turn (measured, 2026-12-03). Any other field in
// it is refused and the refusal closes the socket (1007, "Unknown name ... at
// 'context_update'"), so the three builders below are the only ways to write
// one: no builder takes a voice, a turn-detection setting or anything else.
//
// An update that names one field leaves the other as it was; one frame may name
// both and both apply.
type contextUpdateFrame struct {
	ContextUpdate contextUpdateBody `json:"contextUpdate"`
}

type contextUpdateBody struct {
	SystemInstruction *content     `json:"systemInstruction,omitempty"`
	Tools             *toolsUpdate `json:"tools,omitempty"`
}

type toolsUpdate struct {
	Tools []toolDeclarations `json:"tools"`
}

// buildInstructionUpdate replaces the standing instructions.
func buildInstructionUpdate(instructions string) ([]byte, error) {
	return marshalFrame(contextUpdateFrame{ContextUpdate: contextUpdateBody{
		SystemInstruction: &content{Parts: []part{{Text: instructions}}},
	}})
}

// buildToolsUpdate replaces the tool list. An empty list removes every tool
// and goes up as an empty array, never null.
func buildToolsUpdate(tools []provider.ToolSpec) ([]byte, error) {
	declarations := buildTools(tools)
	if declarations == nil {
		declarations = []toolDeclarations{}
	}
	return marshalFrame(contextUpdateFrame{ContextUpdate: contextUpdateBody{
		Tools: &toolsUpdate{Tools: declarations},
	}})
}

// buildContextUpdate replaces the instructions and the tool list in one frame,
// which is how a phase change goes up. An empty list removes every tool.
func buildContextUpdate(instructions string, tools []provider.ToolSpec) ([]byte, error) {
	declarations := buildTools(tools)
	if declarations == nil {
		declarations = []toolDeclarations{}
	}
	return marshalFrame(contextUpdateFrame{ContextUpdate: contextUpdateBody{
		SystemInstruction: &content{Parts: []part{{Text: instructions}}},
		Tools:             &toolsUpdate{Tools: declarations},
	}})
}

func marshalFrame(frame any) ([]byte, error) {
	data, err := json.Marshal(frame)
	if err != nil {
		return nil, fmt.Errorf("encode outbound frame: %w", err)
	}
	return data, nil
}

// geminiSchema is the flow's JSON Schema in the form this API's schema type
// takes.
//
// The one difference is "type": here it is a protobuf enum whose JSON names are
// STRING, OBJECT, ARRAY and the rest, while the schemas in this repository use
// JSON Schema's lowercase. The names are rewritten recursively and nothing else
// is touched: a keyword this API does not know is left in place to be refused
// with a message that names it, a better failure than a field silently
// dropped. (The predecessor model accepted lowercase too; the rewrite stays
// because acceptance is not evidence that tool calling behaves the same.)
// Re-encoding sorts object keys, which is harmless for a schema.
func geminiSchema(parameters json.RawMessage) json.RawMessage {
	if len(parameters) == 0 {
		return nil
	}
	var schema any
	if err := json.Unmarshal(parameters, &schema); err != nil {
		// Flow schemas are validated at load; passing the bytes through leaves
		// the provider to refuse them, the honest failure.
		return parameters
	}
	rewritten, err := json.Marshal(upperCaseSchemaTypes(schema))
	if err != nil {
		return parameters
	}
	return rewritten
}

// upperCaseSchemaTypes walks a decoded schema and puts every "type" into the
// casing the enum uses.
func upperCaseSchemaTypes(node any) any {
	object, isObject := node.(map[string]any)
	if !isObject {
		if list, isList := node.([]any); isList {
			for i, item := range list {
				list[i] = upperCaseSchemaTypes(item)
			}
		}
		return node
	}
	for key, value := range object {
		switch key {
		case "type":
			object[key] = upperCaseTypeName(value)
		case "properties", "$defs", "definitions":
			// A map from a name to a schema: the names are the flow's, only
			// what they point at is a schema.
			object[key] = upperCaseSchemaMap(value)
		case "items", "additionalProperties", "anyOf", "oneOf", "allOf", "prefixItems":
			object[key] = upperCaseSchemaTypes(value)
		}
	}
	return object
}

func upperCaseSchemaMap(node any) any {
	object, isObject := node.(map[string]any)
	if !isObject {
		return node
	}
	for name, schema := range object {
		object[name] = upperCaseSchemaTypes(schema)
	}
	return object
}

// upperCaseTypeName handles both forms a type takes: one name, or a list where
// the first that is not "null" is the one this API can express.
func upperCaseTypeName(value any) any {
	switch typed := value.(type) {
	case string:
		return strings.ToUpper(typed)
	case []any:
		for _, name := range typed {
			text, isText := name.(string)
			if isText && strings.ToLower(text) != "null" {
				return strings.ToUpper(text)
			}
		}
	}
	return value
}

//
// Downstream.
//

// message is one decoded server frame. A frame may carry several keys (usage
// rides the turn's end), so every field is independent and the zero message is
// "nothing": the service sends about a hundred empty {} frames a session, and
// an empty frame is not an event.
type message struct {
	IsSetupComplete bool

	// Audio is every inline audio part of the model turn, in order. Data is
	// base64 as sent; decode it with audioPart.AppendPCM.
	Audio []audioPart
	// InputText is the caller's whole utterance, one frame at its end: no
	// partials and no final marker. OutputText is a fragment of the model's
	// words riding an audio frame; some frames carry the object with no text,
	// which decodes to empty.
	InputText  string
	OutputText string
	// Interrupted, IsGenerationComplete and IsTurnComplete are the turn
	// boundaries. A turn that completes ends twice (generation, then turn); an
	// interrupted one gets no generationComplete, only the turnComplete with
	// its usage. Interrupted and a voiceActivity start arrive in either order.
	Interrupted          bool
	IsGenerationComplete bool
	IsTurnComplete       bool

	ToolCalls []functionCall
	// CancelledCallIDs are calls the server withdrew (toolCallCancellation);
	// an interrupted flag and a turnComplete follow, and the call is not issued
	// again.
	CancelledCallIDs []string

	Usage *usage
	// GoAway is set when the server announced the end of the connection.
	GoAway *goAway

	// VoiceActivity is the service's own detection of speech in the uplink
	// (a top-level voiceActivity key).
	VoiceActivity *voiceActivity

	// Unknown names every top-level key this decoder does not know, in no
	// particular order. A new key is information, never an error.
	Unknown []string
}

// IsEmpty reports whether the frame carried nothing this client acts on:
// nothing decoded, no unknown key, and no turn boundary. A sessionResumption
// update, decoded and ignored, leaves the message empty too.
func (m *message) IsEmpty() bool {
	return !m.IsSetupComplete && len(m.Audio) == 0 && m.InputText == "" && m.OutputText == "" &&
		!m.Interrupted && !m.IsGenerationComplete && !m.IsTurnComplete &&
		len(m.ToolCalls) == 0 && len(m.CancelledCallIDs) == 0 && m.Usage == nil &&
		m.GoAway == nil && m.VoiceActivity == nil && len(m.Unknown) == 0
}

// activityKind is what a voiceActivity frame says.
type activityKind int

const (
	// activityUnknown is a type this client does not know; the frame is carried,
	// not refused.
	activityUnknown activityKind = iota
	activityStart
	activityEnd
)

// voiceActivity is {"type":"ACTIVITY_START"|"ACTIVITY_END","audioOffset":"1.160s"}:
// the offset is into the audio this session has been sent.
type voiceActivity struct {
	Kind        activityKind
	AudioOffset time.Duration
}

// UnmarshalJSON reads the type and the "<seconds>s" offset. An unknown type is
// activityUnknown and an absent or unparsable offset is zero, never an error.
func (v *voiceActivity) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type        string `json:"type"`
		AudioOffset string `json:"audioOffset"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	switch raw.Type {
	case "ACTIVITY_START":
		v.Kind = activityStart
	case "ACTIVITY_END":
		v.Kind = activityEnd
	default:
		v.Kind = activityUnknown
	}
	v.AudioOffset, _ = time.ParseDuration(raw.AudioOffset)
	return nil
}

// audioPart is one inline audio blob of a model turn.
type audioPart struct {
	MimeType string
	// Data is the base64 text. The fast decoder (fastframe.go) leaves it empty
	// and fills pcm instead, so a frame costs one allocation for its audio.
	Data string

	// pcm is the decoded audio when isDecoded; the part owns it.
	pcm       []byte
	isDecoded bool
}

// AppendPCM appends the decoded bytes of the part to dst and returns it. A part
// whose base64 is not valid yields an error and leaves dst as it was: one bad
// part is not a reason to end a call, so the caller decides.
func (p audioPart) AppendPCM(dst []byte) ([]byte, error) {
	if p.isDecoded {
		if len(dst) == 0 && cap(dst) == 0 {
			return p.pcm, nil
		}
		return append(dst, p.pcm...), nil
	}
	start := len(dst)
	dst = growBy(dst, base64.StdEncoding.DecodedLen(len(p.Data)))
	n, err := base64.StdEncoding.Decode(dst[start:], []byte(p.Data))
	if err != nil {
		return dst[:start], fmt.Errorf("decode audio part: %w", err)
	}
	return dst[:start+n], nil
}

// functionCall arrives whole (arguments are never streamed). Two calls of one
// turn arrive as two frames of one call each; the decoder keeps a list anyway.
type functionCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// usage is what one response cost, on the frame that ends it: per response, not
// cumulative. TotalTokenCount is PromptTokenCount plus ResponseTokenCount;
// ThoughtsTokenCount is not part of it and is sometimes absent (zero). The
// prompt count re-counts the whole context every response, so summing it over a
// call overstates the input. An interrupted turn has no response details.
type usage struct {
	PromptTokenCount   int `json:"promptTokenCount"`
	ResponseTokenCount int `json:"responseTokenCount"`
	ThoughtsTokenCount int `json:"thoughtsTokenCount"`
	TotalTokenCount    int `json:"totalTokenCount"`
}

// goAway announces the connection's end; TimeLeft is a duration string such as
// "30s". Never sent in a 20 minute probe, so it is tested only against a frame
// written from the documentation.
type goAway struct {
	TimeLeft string `json:"timeLeft"`
}

// Remaining parses TimeLeft; an unparsable or absent value is zero.
func (g *goAway) Remaining() time.Duration {
	if g == nil {
		return 0
	}
	left, err := time.ParseDuration(g.TimeLeft)
	if err != nil {
		return 0
	}
	return left
}

// The server's own shapes, decoded per key.

type serverContent struct {
	ModelTurn           *modelTurn     `json:"modelTurn"`
	InputTranscription  *transcription `json:"inputTranscription"`
	OutputTranscription *transcription `json:"outputTranscription"`
	GenerationComplete  bool           `json:"generationComplete"`
	TurnComplete        bool           `json:"turnComplete"`
	Interrupted         bool           `json:"interrupted"`
}

type modelTurn struct {
	Parts []modelPart `json:"parts"`
}

type modelPart struct {
	InlineData *inlineData `json:"inlineData"`
}

type inlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type transcription struct {
	Text string `json:"text"`
}

type toolCallBody struct {
	FunctionCalls []functionCall `json:"functionCalls"`
}

type toolCallCancellation struct {
	IDs []string `json:"ids"`
}

// decodeServerFrame decodes one server frame. Only a frame that is not a JSON
// object (or a known key whose value has the wrong shape) is an error; an
// empty object is the zero message and an unknown key is listed, never
// refused. Whitespace and the websocket opcode are irrelevant: the service
// sends pretty-printed JSON in binary frames.
func decodeServerFrame(data []byte) (message, error) {
	if m, ok := decodeFastFrame(data); ok {
		return m, nil
	}
	return decodeGeneralFrame(data)
}

// decodeGeneralFrame is the decoder for every frame: the fast path in
// fastframe.go answers only the common shapes and defers to this one for the
// rest, and the two must agree (TestTheFastDecoderAgreesWithTheGeneralOne).
func decodeGeneralFrame(data []byte) (message, error) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return message{}, fmt.Errorf("decode server frame: %w", err)
	}
	var m message
	for key, raw := range keys {
		var err error
		switch key {
		case "setupComplete":
			m.IsSetupComplete = true
		case "serverContent":
			err = m.decodeContent(raw)
		case "toolCall":
			var body toolCallBody
			if err = json.Unmarshal(raw, &body); err == nil {
				m.ToolCalls = body.FunctionCalls
			}
		case "toolCallCancellation":
			var body toolCallCancellation
			if err = json.Unmarshal(raw, &body); err == nil {
				m.CancelledCallIDs = body.IDs
			}
		case "usageMetadata":
			var body usage
			if err = json.Unmarshal(raw, &body); err == nil {
				m.Usage = &body
			}
		case "goAway":
			var body goAway
			if err = json.Unmarshal(raw, &body); err == nil {
				m.GoAway = &body
			}
		case "sessionResumptionUpdate":
			// Sent unasked, once, right after setupComplete. The call is never
			// resumed (owner decision), so the handle is not even read.
		case "voiceActivity":
			var body voiceActivity
			if err = json.Unmarshal(raw, &body); err == nil {
				m.VoiceActivity = &body
			}
		default:
			m.Unknown = append(m.Unknown, key)
		}
		if err != nil {
			return message{}, fmt.Errorf("decode %s: %w", key, err)
		}
	}
	return m, nil
}

func (m *message) decodeContent(raw json.RawMessage) error {
	var body serverContent
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	if body.ModelTurn != nil {
		for _, p := range body.ModelTurn.Parts {
			if p.InlineData != nil && p.InlineData.Data != "" {
				m.Audio = append(m.Audio, audioPart{MimeType: p.InlineData.MimeType, Data: p.InlineData.Data})
			}
		}
	}
	if body.InputTranscription != nil {
		m.InputText = body.InputTranscription.Text
	}
	if body.OutputTranscription != nil {
		m.OutputText = body.OutputTranscription.Text
	}
	m.Interrupted = body.Interrupted
	m.IsGenerationComplete = body.GenerationComplete
	m.IsTurnComplete = body.TurnComplete
	return nil
}
