// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"encoding/base64"
	"unicode/utf8"
)

// decodeFastFrame decodes the frame that makes up nearly all of a call's
// downlink: a serverContent whose content is only a modelTurn of inline audio
// parts, a transcription or a turn flag, written with plain ASCII keys and
// strings without escapes. The base64 is decoded straight from the frame bytes
// into the part's own slice, where the general decoder copies it to a string,
// decodes it to a map, a struct and a string again (13 allocations and 33 KB
// for one 11 KB frame).
//
// It answers (message, true) only when it is certain the general decoder would
// produce the same message. Anything else returns false and the caller runs
// decodeGeneralFrame: another top-level key, a duplicate or differently cased
// key, null, an escape in a string, a part with anything but inlineData, bad
// base64, text that is not UTF-8, trailing bytes. Nothing here may return an
// error or a different message for a frame the general decoder would take.
func decodeFastFrame(data []byte) (message, bool) {
	sc := scanner{b: data}
	var m message
	if !sc.open() || !sc.keyIs("serverContent") || !sc.open() {
		return message{}, false
	}
	var seen [6]bool
	for first := true; ; first = false {
		sc.skipSpace()
		if sc.peek() == '}' {
			sc.i++
			break
		}
		if !first && !sc.lit(',') {
			return message{}, false
		}
		key, ok := sc.str()
		if !ok || !sc.lit(':') {
			return message{}, false
		}
		var idx int
		switch string(key) {
		case "modelTurn":
			idx = 0
		case "inputTranscription":
			idx = 1
		case "outputTranscription":
			idx = 2
		case "generationComplete":
			idx = 3
		case "turnComplete":
			idx = 4
		case "interrupted":
			idx = 5
		default:
			return message{}, false
		}
		if seen[idx] {
			return message{}, false
		}
		seen[idx] = true
		switch idx {
		case 0:
			if !sc.modelTurn(&m) {
				return message{}, false
			}
		case 1, 2:
			text, ok := sc.transcription()
			if !ok {
				return message{}, false
			}
			if idx == 1 {
				m.InputText = text
			} else {
				m.OutputText = text
			}
		default:
			value, ok := sc.boolean()
			if !ok {
				return message{}, false
			}
			switch idx {
			case 3:
				m.IsGenerationComplete = value
			case 4:
				m.IsTurnComplete = value
			default:
				m.Interrupted = value
			}
		}
	}
	sc.skipSpace()
	if !sc.lit('}') {
		return message{}, false
	}
	sc.skipSpace()
	if sc.i != len(sc.b) {
		return message{}, false
	}
	return m, true
}

// scanner reads the little JSON the fast path accepts. Every method reports
// false on anything it does not recognise; none of them recovers.
type scanner struct {
	b []byte
	i int
}

func (s *scanner) skipSpace() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

func (s *scanner) peek() byte {
	if s.i < len(s.b) {
		return s.b[s.i]
	}
	return 0
}

// lit consumes c after white space.
func (s *scanner) lit(c byte) bool {
	s.skipSpace()
	if s.peek() != c {
		return false
	}
	s.i++
	return true
}

// open consumes an object's opening brace.
func (s *scanner) open() bool { return s.lit('{') }

// keyIs consumes the key name and its colon.
func (s *scanner) keyIs(name string) bool {
	key, ok := s.str()
	return ok && string(key) == name && s.lit(':')
}

// str reads a string without escapes or control bytes and returns its bytes
// inside the frame.
func (s *scanner) str() ([]byte, bool) {
	s.skipSpace()
	if s.peek() != '"' {
		return nil, false
	}
	start := s.i + 1
	for j := start; j < len(s.b); j++ {
		switch c := s.b[j]; {
		case c == '"':
			s.i = j + 1
			return s.b[start:j], true
		case c == '\\' || c < 0x20:
			return nil, false
		}
	}
	return nil, false
}

func (s *scanner) boolean() (bool, bool) {
	s.skipSpace()
	switch {
	case len(s.b)-s.i >= 4 && string(s.b[s.i:s.i+4]) == "true":
		s.i += 4
		return true, true
	case len(s.b)-s.i >= 5 && string(s.b[s.i:s.i+5]) == "false":
		s.i += 5
		return false, true
	}
	return false, false
}

// transcription reads {"text":"..."} (or {}).
func (s *scanner) transcription() (string, bool) {
	if !s.open() {
		return "", false
	}
	var text string
	hasText := false
	for first := true; ; first = false {
		s.skipSpace()
		if s.peek() == '}' {
			s.i++
			return text, true
		}
		if !first && !s.lit(',') {
			return "", false
		}
		if hasText || !s.keyIs("text") {
			return "", false
		}
		raw, ok := s.str()
		if !ok || !utf8.Valid(raw) {
			return "", false
		}
		text, hasText = string(raw), true
	}
}

// modelTurn reads {"parts":[...],"role":"..."} into m.Audio. A part is
// {"inlineData":{"data":"...","mimeType":"..."}} and nothing else; a part
// with empty data adds nothing, as in the general decoder.
func (s *scanner) modelTurn(m *message) bool {
	if !s.open() {
		return false
	}
	hasParts, hasRole := false, false
	for first := true; ; first = false {
		s.skipSpace()
		if s.peek() == '}' {
			s.i++
			return true
		}
		if !first && !s.lit(',') {
			return false
		}
		key, ok := s.str()
		if !ok || !s.lit(':') {
			return false
		}
		switch string(key) {
		case "parts":
			if hasParts || !s.parts(m) {
				return false
			}
			hasParts = true
		case "role":
			if hasRole {
				return false
			}
			if _, ok := s.str(); !ok {
				return false
			}
			hasRole = true
		default:
			return false
		}
	}
}

func (s *scanner) parts(m *message) bool {
	if !s.lit('[') {
		return false
	}
	for first := true; ; first = false {
		s.skipSpace()
		if s.peek() == ']' {
			s.i++
			return true
		}
		if !first && !s.lit(',') {
			return false
		}
		if !s.open() {
			return false
		}
		// An empty part {} adds nothing.
		s.skipSpace()
		if s.peek() == '}' {
			s.i++
			continue
		}
		if !s.keyIs("inlineData") || !s.inlineData(m) || !s.lit('}') {
			return false
		}
	}
}

func (s *scanner) inlineData(m *message) bool {
	if !s.open() {
		return false
	}
	var mime, data []byte
	hasMime, hasData := false, false
	for first := true; ; first = false {
		s.skipSpace()
		if s.peek() == '}' {
			s.i++
			break
		}
		if !first && !s.lit(',') {
			return false
		}
		key, ok := s.str()
		if !ok || !s.lit(':') {
			return false
		}
		value, ok := s.str()
		if !ok {
			return false
		}
		switch string(key) {
		case "data":
			if hasData {
				return false
			}
			data, hasData = value, true
		case "mimeType":
			if hasMime {
				return false
			}
			mime, hasMime = value, true
		default:
			return false
		}
	}
	if !utf8.Valid(mime) {
		return false
	}
	if len(data) == 0 {
		return true
	}
	pcm := make([]byte, base64.StdEncoding.DecodedLen(len(data)))
	n, err := base64.StdEncoding.Decode(pcm, data)
	if err != nil {
		return false
	}
	part := audioPart{pcm: pcm[:n], isDecoded: true}
	if string(mime) == outputAudioMime {
		part.MimeType = outputAudioMime
	} else {
		part.MimeType = string(mime)
	}
	m.Audio = append(m.Audio, part)
	return true
}
