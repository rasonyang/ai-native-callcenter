// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

// "Off" has to be sayable. An empty environment value means unset everywhere
// in this configuration, so it can never blank a default that is not empty.
func TestCallerTranscriptionCanBeOverriddenAndTurnedOff(t *testing.T) {
	stock := OpenAIProfile().TranscribeModel

	kept := ApplyOverride(OpenAIProfile(), Override{})
	if kept.TranscribeModel != stock {
		t.Errorf("TranscribeModel = %q with no override, want the profile's %q",
			kept.TranscribeModel, stock)
	}

	replaced := ApplyOverride(OpenAIProfile(), Override{TranscribeModel: "another-model"})
	if replaced.TranscribeModel != "another-model" {
		t.Errorf("TranscribeModel = %q, want the override", replaced.TranscribeModel)
	}

	off := ApplyOverride(OpenAIProfile(), Override{TranscribeOff: true})
	if off.TranscribeModel != "" {
		t.Errorf("TranscribeModel = %q with transcription off, want empty — a "+
			"deployment that says off and gets transcription anyway is worse "+
			"than one that cannot say it", off.TranscribeModel)
	}

	// Off outranks a model named alongside it: saying both is a contradiction,
	// and the safe reading of a contradiction is the one that sends less.
	both := ApplyOverride(OpenAIProfile(),
		Override{TranscribeModel: "another-model", TranscribeOff: true})
	if both.TranscribeModel != "" {
		t.Errorf("TranscribeModel = %q, want off to win", both.TranscribeModel)
	}
}

// What actually goes on the wire, for both dialects, with the stock profiles.
// The profile field is only half the answer: the Beta branch of
// buildSessionUpdate never reads it, which is why setting one there would be
// dead configuration rather than a fix.
func TestTheSessionUpdateAsksForCallerTranscriptionOnlyWhereItIsRead(t *testing.T) {
	openai := &Realtime{profile: OpenAIProfile()}
	update := openai.buildSessionUpdate(SessionConfig{}, false)
	audio, _ := update["session"].(map[string]any)["audio"].(map[string]any)
	input, _ := audio["input"].(map[string]any)
	transcription, ok := input["transcription"].(map[string]any)
	if !ok {
		t.Fatalf("the openai session.update carries no transcription: %v", input)
	}
	if transcription["model"] != OpenAIProfile().TranscribeModel {
		t.Errorf("transcription model = %v, want %q",
			transcription["model"], OpenAIProfile().TranscribeModel)
	}

	// The one retry after a rejection drops the optional fields, transcription
	// among them. Left as it is deliberately — a session that will not start
	// is worse than one that starts without the caller's words — but it means
	// a rejected session.update silently costs the caller's transcript, and
	// that is worth having written down somewhere other than a comment.
	reduced := openai.buildSessionUpdate(SessionConfig{}, true)
	audio, _ = reduced["session"].(map[string]any)["audio"].(map[string]any)
	input, _ = audio["input"].(map[string]any)
	if _, present := input["transcription"]; present {
		t.Error("the reduced retry still asks for transcription; it exists to drop " +
			"exactly the fields a vendor might have rejected")
	}

	qwen := &Realtime{profile: QwenProfile()}
	beta := qwen.buildSessionUpdate(SessionConfig{}, false)["session"].(map[string]any)
	if _, present := beta["transcription"]; present {
		t.Error("the beta dialect sent a transcription field it does not define")
	}
	if _, present := beta["audio"]; present {
		t.Error("the beta dialect sent the GA audio shape")
	}
}

// The gateway serves the GA shape only, and names its rate on the wire because
// it accepts exactly one. Getting this wrong is a rejected session.update, not
// a degraded call.
func TestTheGatewaySessionUpdateNamesLinearAudioAndItsRate(t *testing.T) {
	profile := GatewayProfile()
	gateway := &Realtime{profile: profile}

	cfg := SessionConfig{}
	cfg.InputFormat, cfg.OutputFormat = profile.FormatsFor(media.LawMu)
	session := gateway.buildSessionUpdate(cfg, false)["session"].(map[string]any)

	if session["type"] != "realtime" {
		t.Errorf("session.type = %v, want realtime — the beta shape is rejected there",
			session["type"])
	}
	audio, _ := session["audio"].(map[string]any)
	input, _ := audio["input"].(map[string]any)
	format, _ := input["format"].(map[string]any)
	if format["type"] != "audio/pcm" || format["rate"] != 24000 {
		t.Errorf("input format = %v, want audio/pcm at 24000", format)
	}

	// Asking for transcription it only echoes would be configuration nothing
	// reads — the same dead setting the qwen profile refuses to carry.
	if _, present := input["transcription"]; present {
		t.Error("the gateway session.update asks for a transcription model whose " +
			"value the gateway only echoes; the recogniser is configured there")
	}
}

// The linear-audio profiles are chosen by name, and their rates are what the
// vendor's socket accepts: a profile that claimed G.711 here would put PCMU on
// a socket that takes none, and the call would fail on the first frame rather
// than at startup. Every rate is an integer factor of the telephone rate, which
// is why no arbitrary-ratio resampler exists in this repository.
func TestTheLinearProfilesReachTheCallerBothWays(t *testing.T) {
	for _, tt := range []struct {
		stock     Profile
		apiKeyEnv string
		in, out   media.AudioFormat
	}{
		{GatewayProfile(), "REALTIME_API_KEY", media.PCM16Format(24000), media.PCM16Format(24000)},
		{DoubaoProfile(), "DOUBAO_API_KEY",
			media.PCM16Format(media.RateProviderIn), media.PCM16Format(media.RateProviderOut)},
	} {
		t.Run(tt.stock.Name, func(t *testing.T) {
			profile := ApplyOverride(tt.stock, Override{})
			if profile.APIKeyEnv != tt.apiKeyEnv {
				t.Errorf("credential = %q, want %s", profile.APIKeyEnv, tt.apiKeyEnv)
			}
			for _, law := range []media.Law{media.LawMu, media.LawAlaw} {
				input, output := profile.FormatsFor(law)
				if input != tt.in || output != tt.out {
					t.Errorf("%s formats = %s / %s, want %s / %s", law, input, output, tt.in, tt.out)
				}
				if _, err := media.NewConverter(media.G711Format(law), input); err != nil {
					t.Errorf("caller audio cannot reach %s on %s: %v", profile.Name, law, err)
				}
				if _, err := media.NewConverter(output, media.G711Format(law)); err != nil {
					t.Errorf("%s audio cannot reach the caller on %s: %v", profile.Name, law, err)
				}
			}
		})
	}
}

// Gemini's profile is checked through its own constructor: PCM16 at 8 kHz up (no resampling, a decode of
// the caller's G.711), PCM16 at 24 kHz down, for both laws.
func TestTheGeminiProfileReachesTheCallerBothWays(t *testing.T) {
	profile := GeminiProfile()
	if profile.AcceptsG711 {
		t.Fatal("the profile claims G.711 on a socket that takes none")
	}
	for _, law := range []media.Law{media.LawMu, media.LawAlaw} {
		input, output := profile.FormatsFor(law)
		if input != media.PCM16Format(8000) || output != media.PCM16Format(24000) {
			t.Errorf("%s formats = %s / %s, want pcm16@8000 / pcm16@24000", law, input, output)
		}
		if _, err := media.NewConverter(media.G711Format(law), input); err != nil {
			t.Errorf("caller audio cannot reach gemini on %s: %v", law, err)
		}
		if _, err := media.NewConverter(output, media.G711Format(law)); err != nil {
			t.Errorf("gemini audio cannot reach the caller on %s: %v", law, err)
		}
	}
}

// The flow's temperature reaches only the profiles whose session object has a
// field for it. The GA dialect has none, so sending it there would risk a
// rejected session.update; the retry after a rejection drops it with the other
// optional fields; an unset temperature changes nothing anywhere.
func TestTheSessionUpdateCarriesTheFlowsTemperatureOnlyWhereItIsAccepted(t *testing.T) {
	temperature := 0.3
	cases := []struct {
		name    string
		profile Profile
		isSent  bool
	}{
		{"qwen", QwenProfile(), true},
		{"openai", OpenAIProfile(), false},
		{"grok", GrokProfile(), false},
		{"gateway", GatewayProfile(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &Realtime{profile: tc.profile}
			for _, isReduced := range []bool{false, true} {
				set := client.buildSessionUpdate(SessionConfig{Temperature: &temperature}, isReduced)["session"].(map[string]any)
				got, isPresent := set["temperature"]
				if isWanted := tc.isSent && !isReduced; isPresent != isWanted {
					t.Fatalf("reduced=%v: temperature present = %v, want %v", isReduced, isPresent, isWanted)
				}
				if isPresent && got != temperature {
					t.Errorf("session.temperature = %v, want %v", got, temperature)
				}
				unset := client.buildSessionUpdate(SessionConfig{}, isReduced)["session"].(map[string]any)
				if _, isPresent := unset["temperature"]; isPresent {
					t.Errorf("reduced=%v: an unset temperature was sent", isReduced)
				}
			}
		})
	}
}

// transcriptionOf returns what a session.update carries for the caller's
// transcription in this profile's dialect, and whether it carries any.
func transcriptionOf(update map[string]any) (map[string]any, bool) {
	session, _ := update["session"].(map[string]any)
	if audio, ok := session["audio"].(map[string]any); ok {
		input, _ := audio["input"].(map[string]any)
		got, isPresent := input["transcription"].(map[string]any)
		return got, isPresent
	}
	got, isPresent := session["input_audio_transcription"].(map[string]any)
	return got, isPresent
}

// #602: qwen names no transcription model (the default varies per session and
// session.created arrives after the opening update), but the call's language
// alone is sent, so a one-syllable reply is not written in another language.
func TestQwenSessionUpdateNamesTheCallsLanguageAndNoModel(t *testing.T) {
	qwen := &Realtime{profile: QwenProfile()}
	for _, tc := range []struct{ language, want string }{
		{"zh-CN", "zh"},
		{"zh", "zh"},
		{"en", "en"},
		{"en_US", "en"},
	} {
		got, isPresent := transcriptionOf(qwen.buildSessionUpdate(SessionConfig{Language: tc.language}, false))
		if !isPresent || len(got) != 1 || got["language"] != tc.want {
			t.Errorf("language %q: input_audio_transcription = %v, want exactly {language: %q}", tc.language, got, tc.want)
		}
	}
	if _, isPresent := transcriptionOf(qwen.buildSessionUpdate(SessionConfig{}, false)); isPresent {
		t.Error("an empty call language still sent a transcription field")
	}
	if _, isPresent := transcriptionOf(qwen.buildSessionUpdate(SessionConfig{Language: "zh-CN"}, true)); isPresent {
		t.Error("the reduced retry still sent the transcription language")
	}

	off := QwenProfile()
	off.AcceptsTranscriptionLanguage = false
	if _, isPresent := transcriptionOf((&Realtime{profile: off}).buildSessionUpdate(SessionConfig{Language: "zh-CN"}, false)); isPresent {
		t.Error("a Beta profile without the trait sent a transcription field")
	}
}

// The trait means the same in the GA dialect: no model named, the language
// alone. With a model named, the existing path is unchanged.
func TestGASessionUpdateTranscriptionLanguageTrait(t *testing.T) {
	profile := GrokProfile()
	if profile.TranscribeModel != "" {
		t.Fatalf("grok names a transcription model: %q", profile.TranscribeModel)
	}
	if _, isPresent := transcriptionOf((&Realtime{profile: profile}).buildSessionUpdate(SessionConfig{Language: "zh-CN"}, false)); isPresent {
		t.Error("a GA profile without the trait and without a model sent a transcription field")
	}
	profile.AcceptsTranscriptionLanguage = true
	client := &Realtime{profile: profile}
	got, isPresent := transcriptionOf(client.buildSessionUpdate(SessionConfig{Language: "zh-CN"}, false))
	if !isPresent || len(got) != 1 || got["language"] != "zh" {
		t.Errorf("audio.input.transcription = %v, want exactly {language: zh}", got)
	}
	if _, isPresent := transcriptionOf(client.buildSessionUpdate(SessionConfig{Language: "zh-CN"}, true)); isPresent {
		t.Error("the reduced GA retry still sent the transcription language")
	}

	named := &Realtime{profile: OpenAIProfile()}
	got, _ = transcriptionOf(named.buildSessionUpdate(SessionConfig{Language: "zh-CN"}, false))
	if got["model"] != OpenAIProfile().TranscribeModel || got["language"] != "zh" {
		t.Errorf("a named model changed: %v", got)
	}
}
