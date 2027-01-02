// SPDX-License-Identifier: Apache-2.0

// Package calleesim plays the called party of an outbound call: a SIP user
// agent server that answers as a scenario file says, so the path from a real
// SIP response through the switch to a campaign outcome can be checked
// without a person holding a phone.
//
// It is a test tool. It reuses the SIP, SDP and RTP code of internal/voice,
// records every dialog it handled, and is built from the repository like
// aicc-loadgen; it is not shipped in a release.
package calleesim

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
)

// Uplink kinds: what the callee sends towards the caller.
const (
	UplinkSilence = "SILENCE"
	UplinkTone    = "TONE"
	UplinkWAV     = "WAV"
	// UplinkBursts is silence with bursts of a tone at set times, counted
	// from the moment media starts: a callee that says "hello" after a pause.
	UplinkBursts = "BURSTS"
	// UplinkTurns is a list of turns, each started by a trigger on the
	// conversation (what was heard) and carrying one tone, file, text or
	// hang-up.
	UplinkTurns = "TURNS"
)

// Scenario maps a dialled number (the user part of the Request-URI, matched
// exactly) to the behaviours of its successive attempts.
type Scenario struct {
	Numbers map[string][]Behaviour `json:"numbers"`
}

// Behaviour is how one attempt on a number is answered.
type Behaviour struct {
	// Provisionals are sent in order of AtMs, counted from the INVITE.
	Provisionals []Provisional `json:"provisionals,omitempty"`
	// Challenge, when set, answers the first INVITE with a 401 or a 407 and
	// plays the rest of the behaviour only to an INVITE with the right
	// credentials.
	Challenge *Challenge `json:"challenge,omitempty"`
	// FinalStatus is 200 or any 4xx, 5xx or 6xx. Zero means 200.
	FinalStatus int `json:"finalStatus,omitempty"`
	// FinalAfterMs is the delay from the INVITE to the final response.
	FinalAfterMs int `json:"finalAfterMs,omitempty"`
	// ByeAfterMs, when set, makes the callee hang up this long after the 200
	// OK. Absent means it never does.
	ByeAfterMs *int `json:"byeAfterMs,omitempty"`
	// IsDownlinkKept keeps the dialog's received audio as one 8 kHz mono
	// 16-bit WAV beside the simulator's record (-out's directory), named on
	// the dialog record as downlinkAudioFile. A dialog that ended before
	// media started has none.
	IsDownlinkKept bool `json:"isDownlinkKept,omitempty"`
	// Uplink is the audio sent to the caller from the moment media starts.
	Uplink Uplink `json:"uplink,omitempty"`
}

// Challenge is a carrier that authenticates the trunk (RFC 3261 section 22):
// Status with the matching challenge header and a fresh nonce, then the INVITE
// that comes back with the next CSeq is judged by its digest.
type Challenge struct {
	// Status is 401 (WWW-Authenticate) or 407 (Proxy-Authenticate).
	Status int `json:"status"`
	// Username and Password are the credentials the callee accepts.
	Username string `json:"username"`
	Password string `json:"password"`
	// RefusalStatus is the final response to any other credentials. Zero is
	// Status again, with another fresh nonce.
	RefusalStatus int `json:"refusalStatus,omitempty"`
}

// Provisional is a 1xx response.
type Provisional struct {
	// Status is 180 or 183.
	Status int `json:"status"`
	AtMs   int `json:"atMs,omitempty"`
	// EarlyMedia attaches an SDP answer (183 only) and opens the media path.
	EarlyMedia bool `json:"earlyMedia,omitempty"`
}

// Uplink selects the callee's audio.
type Uplink struct {
	// Kind is SILENCE (the default), TONE, WAV, BURSTS or TURNS.
	Kind string `json:"kind,omitempty"`
	// FrequencyHz of the tone; 440 when zero.
	FrequencyHz int `json:"frequencyHz,omitempty"`
	// Bursts are the tone's bursts for BURSTS, each timed from media start
	// (the moment the simulator opens its RTP path, recorded as
	// DialogRecord.UplinkStartedAfterInviteMs); everything between them is
	// silence.
	Bursts []Burst `json:"bursts,omitempty"`
	// File is an 8 kHz mono 16-bit PCM WAV, played once, for WAV.
	File string `json:"file,omitempty"`
	// Turns are the conversation's turns for TURNS, in order; a hang-up must
	// be last and needs finalStatus 200.
	Turns []Turn `json:"turns,omitempty"`
	// Echo mixes what the callee hears into what it sends, on any kind: a
	// phone on its loudspeaker.
	Echo *Echo `json:"echo,omitempty"`
}

// Echo is how the callee's line returns the caller's audio.
type Echo struct {
	// DelayMs is how long after it was heard the audio is sent back, LevelDb
	// its level against what was heard: 0 is as loud, -18 quieter.
	DelayMs int     `json:"delayMs"`
	LevelDb float64 `json:"levelDb"`
	// AfterMs keeps the line clean for this long after media starts, so that
	// an opening can play through before the echo begins.
	AfterMs int `json:"afterMs,omitempty"`
}

// Turn is one turn of a TURNS uplink: when it starts and exactly one of a
// tone, a file, a text or a hang-up.
type Turn struct {
	// When is BOT_QUIET, BOT_SPEAKING or ELAPSED.
	When    string `json:"when"`
	AfterMs int    `json:"afterMs"`
	// ToneMs is a tone of that length, at the uplink's frequencyHz.
	ToneMs *int `json:"toneMs,omitempty"`
	// File is an 8 kHz mono 16-bit PCM WAV, as the WAV kind takes.
	File string `json:"file,omitempty"`
	// Text is synthesised speech from the audio cache; Language and Voice
	// name the language and voice, the voice empty for the engine default.
	Text     string `json:"text,omitempty"`
	Language string `json:"language,omitempty"`
	Voice    string `json:"voice,omitempty"`
	// IsHangup ends the call once the 200 OK has gone out; it must be the last
	// turn and needs finalStatus 200.
	IsHangup bool `json:"isHangup,omitempty"`
}

// Burst is one burst of tone: it sounds from AtMs for DurationMs after media
// starts.
type Burst struct {
	AtMs       int `json:"atMs"`
	DurationMs int `json:"durationMs"`
}

func ParseScenario(data []byte) (*Scenario, error) {
	var s Scenario
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("scenario: %w", err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

func LoadScenario(path string) (*Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseScenario(data)
}

// Validate rejects a scenario the simulator could not play faithfully.
func (s *Scenario) Validate() error {
	for number, behaviours := range s.Numbers {
		if number == "" {
			return fmt.Errorf("scenario: empty number")
		}
		if len(behaviours) == 0 {
			return fmt.Errorf("scenario: number %s has no behaviour", number)
		}
		for i := range behaviours {
			if err := behaviours[i].validate(); err != nil {
				return fmt.Errorf("scenario: number %s attempt %d: %w", number, i, err)
			}
		}
	}
	return nil
}

func (b *Behaviour) validate() error {
	status := b.Final()
	if status != 200 && (status < 400 || status > 699) {
		return fmt.Errorf("finalStatus %d is not 200 or 4xx/5xx/6xx", status)
	}
	if c := b.Challenge; c != nil {
		if c.Status != 401 && c.Status != 407 {
			return fmt.Errorf("challenge status %d is not 401 or 407", c.Status)
		}
		if c.RefusalStatus != 0 && (c.RefusalStatus < 400 || c.RefusalStatus > 699) {
			return fmt.Errorf("challenge refusalStatus %d is not 4xx/5xx/6xx", c.RefusalStatus)
		}
	}
	if b.FinalAfterMs < 0 {
		return fmt.Errorf("finalAfterMs is negative")
	}
	if b.ByeAfterMs != nil {
		if *b.ByeAfterMs < 0 {
			return fmt.Errorf("byeAfterMs is negative")
		}
		if status != 200 {
			return fmt.Errorf("byeAfterMs needs finalStatus 200")
		}
	}
	for _, p := range b.Provisionals {
		if p.Status != 180 && p.Status != 183 {
			return fmt.Errorf("provisional %d is not 180 or 183", p.Status)
		}
		if p.EarlyMedia && p.Status != 183 {
			return fmt.Errorf("earlyMedia needs status 183")
		}
		if p.AtMs < 0 || p.AtMs > b.FinalAfterMs {
			return fmt.Errorf("provisional atMs %d is outside 0..finalAfterMs", p.AtMs)
		}
	}
	switch b.Uplink.Kind {
	case "", UplinkSilence, UplinkTone:
	case UplinkWAV:
		if b.Uplink.File == "" {
			return fmt.Errorf("uplink WAV needs a file")
		}
	case UplinkBursts:
		if len(b.Uplink.Bursts) == 0 {
			return fmt.Errorf("uplink BURSTS needs at least one burst")
		}
		for i, burst := range b.Uplink.Bursts {
			if burst.AtMs < 0 || burst.DurationMs <= 0 {
				return fmt.Errorf("uplink burst %d: atMs %d must not be negative and durationMs %d must be positive", i, burst.AtMs, burst.DurationMs)
			}
		}
	case UplinkTurns:
		if len(b.Uplink.Turns) == 0 {
			return fmt.Errorf("uplink TURNS needs at least one turn")
		}
		for i := range b.Uplink.Turns {
			if err := b.Uplink.Turns[i].validate(i); err != nil {
				return err
			}
			if b.Uplink.Turns[i].IsHangup {
				if i != len(b.Uplink.Turns)-1 {
					return fmt.Errorf("turn %d: a hang-up must be the last turn", i)
				}
				if status != 200 {
					return fmt.Errorf("turn %d: a hang-up needs finalStatus 200", i)
				}
			}
		}
	default:
		return fmt.Errorf("unknown uplink kind %q", b.Uplink.Kind)
	}
	if e := b.Uplink.Echo; e != nil {
		if e.DelayMs < 20 || e.DelayMs > 2000 {
			return fmt.Errorf("echo delayMs %d is outside 20..2000", e.DelayMs)
		}
		if e.LevelDb > 0 || e.LevelDb < -60 {
			return fmt.Errorf("echo levelDb %g is outside -60..0", e.LevelDb)
		}
		if e.AfterMs < 0 {
			return fmt.Errorf("echo afterMs %d is negative", e.AfterMs)
		}
	}
	if len(b.Uplink.Bursts) > 0 && b.Uplink.Kind != UplinkBursts {
		return fmt.Errorf("uplink bursts need kind BURSTS, not %q", b.Uplink.Kind)
	}
	if len(b.Uplink.Turns) > 0 && b.Uplink.Kind != UplinkTurns {
		return fmt.Errorf("uplink turns need kind TURNS, not %q", b.Uplink.Kind)
	}
	return nil
}

func (t *Turn) validate(index int) error {
	prefix := fmt.Sprintf("turn %d: ", index)
	switch partysim.Trigger(t.When) {
	case partysim.TriggerBotQuiet, partysim.TriggerBotSpeaking, partysim.TriggerElapsed:
	default:
		return fmt.Errorf("%sunknown when %q", prefix, t.When)
	}
	if t.AfterMs < 0 {
		return fmt.Errorf("%safterMs %d is negative", prefix, t.AfterMs)
	}
	if t.When == string(partysim.TriggerBotQuiet) && t.AfterMs < 100 {
		return fmt.Errorf("%sBOT_QUIET afterMs %d is under 100", prefix, t.AfterMs)
	}
	carriers := 0
	if t.ToneMs != nil {
		carriers++
	}
	if t.File != "" {
		carriers++
	}
	if t.Text != "" {
		carriers++
	}
	if t.IsHangup {
		carriers++
	}
	if carriers != 1 {
		return fmt.Errorf("%sa turn carries exactly one of toneMs, file, text or isHangup (got %d)", prefix, carriers)
	}
	if t.ToneMs != nil && *t.ToneMs <= 0 {
		return fmt.Errorf("%stoneMs %d must be positive", prefix, *t.ToneMs)
	}
	if t.Text != "" && t.Language == "" {
		return fmt.Errorf("%stext needs a language", prefix)
	}
	return nil
}

// Final is the final status, with the 200 default applied.
func (b *Behaviour) Final() int {
	if b.FinalStatus == 0 {
		return 200
	}
	return b.FinalStatus
}

// sortedProvisionals returns the provisionals in sending order.
func (b *Behaviour) sortedProvisionals() []Provisional {
	out := append([]Provisional(nil), b.Provisionals...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].AtMs < out[j].AtMs })
	return out
}

// For returns the behaviour of attempt n (zero based) on a number; attempts
// past the end use the last entry. ok is false for a number not in the
// scenario.
func (s *Scenario) For(number string, attempt int) (Behaviour, bool) {
	list := s.Numbers[number]
	if len(list) == 0 {
		return Behaviour{}, false
	}
	if attempt >= len(list) {
		attempt = len(list) - 1
	}
	return list[attempt], true
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }
