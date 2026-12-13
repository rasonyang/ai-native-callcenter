// SPDX-License-Identifier: Apache-2.0

package mockprovider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// VAD mode (#596) makes the default mode's turns answer the uplink instead of
// a timer, the way a provider with server-side turn detection does: a frame
// above silence starts speech, which cancels the response being made
// (response.done, status cancelled, as the engines that cut by themselves do),
// and vadQuietFrames of silence end it: the utterance is committed and
// answered with a reply of the mock's own, and given its scripted transcript
// once the reply has made its call, as a transcriber slower than the model
// delivers it.
//
// The utterances are one queue for the server: the n-th utterance heard, on
// whichever session, is answered with the n-th entry, and any past the end
// with the last. An end-to-end run places its calls one after another, as it
// does for the simulator's n-th-INVITE behaviours.
type VAD struct {
	Utterances []VADUtterance `json:"utterances"`

	mu   sync.Mutex
	next int
}

// VADUtterance is what one utterance is heard as and answered with.
type VADUtterance struct {
	// Text is the callee's words, as the transcriber reports them.
	Text string `json:"text"`
	// SpeakSec is how long the reply speaks; zero says nothing.
	SpeakSec float64 `json:"speakSec,omitempty"`
	// ToolName, when set, makes the reply call this tool with ToolArgs. The
	// call comes before the speech: a reply the application mutes and cancels
	// as it starts has made it all the same.
	ToolName string          `json:"toolName,omitempty"`
	ToolArgs json.RawMessage `json:"toolArgs,omitempty"`
}

// vadQuietFrames is the silence that ends an utterance: 300 ms of 20 ms
// frames, the application's own end-of-greeting measure.
const vadQuietFrames = 15

// LoadVAD reads and validates a VAD file.
func LoadVAD(path string) (*VAD, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseVAD(data)
}

// ParseVAD validates a VAD document. Unknown fields are errors, as in a
// scenario.
func ParseVAD(data []byte) (*VAD, error) {
	var v VAD
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("vad file: %w", err)
	}
	if len(v.Utterances) == 0 {
		return nil, errors.New("vad file: no utterances")
	}
	for i, u := range v.Utterances {
		if u.Text == "" {
			return nil, fmt.Errorf("vad file: utterance %d has no text", i)
		}
	}
	return &v, nil
}

// take is the entry the next utterance is answered with.
func (v *VAD) take() VADUtterance {
	v.mu.Lock()
	defer v.mu.Unlock()
	u := v.Utterances[min(v.next, len(v.Utterances)-1)]
	v.next++
	return u
}

// vadState is a session's speech detection, kept by its read loop alone.
type vadState struct {
	isSpeaking bool
	quiet      int // frames of silence since the last loud one
	heard      int // utterances so far
}

// hearUplink runs speech detection over the levels of one append's frames.
func (s *session) hearUplink(levels []float64) {
	v := s.vad
	for _, level := range levels {
		if level > uplinkSilenceRMS {
			v.quiet = 0
			if !v.isSpeaking {
				v.isSpeaking = true
				v.heard++
				s.speechStarted(vadItemID(v.heard))
				s.mu.Lock()
				isTurn := s.cancelTurn != nil
				s.mu.Unlock()
				if isTurn {
					s.meter.record(func(st *SessionStat) { st.VADCancels++ })
					s.stopTurn()
				}
			}
			continue
		}
		if v.isSpeaking {
			if v.quiet++; v.quiet == vadQuietFrames {
				v.isSpeaking = false
				u := s.server.cfg.VAD.take()
				s.meter.record(func(st *SessionStat) { st.VADTexts = append(st.VADTexts, u.Text) })
				if itemID := vadItemID(v.heard); s.speechEnded(itemID) {
					go s.reply(itemID, u)
				}
			}
		}
	}
}

func vadItemID(n int) string { return fmt.Sprintf("item_vad_%d", n) }

// reply answers an utterance with a response of the mock's own, as turn
// detection that creates responses does, and transcribes it after the reply's
// call: the application has the call before it knows the words, so it judges
// the call against the cut, never a reply it has already muted. A response
// the application asked for in the meantime keeps the floor, and the
// utterance is only transcribed.
func (s *session) reply(itemID string, u VADUtterance) {
	heard := func() { s.transcribed(itemID, u.Text) }
	cancel, id, ok := s.takeFloor()
	if !ok {
		heard()
		s.log.Warn("mockprovider: a turn holds the floor; the utterance is not answered", "text", u.Text)
		return
	}
	defer s.giveFloor(cancel)
	var call *scriptedCall
	if u.ToolName != "" {
		call = &scriptedCall{id: "call_" + id, name: u.ToolName, args: string(u.ToolArgs)}
	}
	s.speak(cancel, id, time.Duration(u.SpeakSec*float64(time.Second)), call, heard)
}
