// SPDX-License-Identifier: Apache-2.0

package gemini

import (
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// The rule that sends a slot tool's result without a turn (a phase that says the
// caller speaks next) is off here until it has been probed on this service: a
// toolResponse is what makes the held turn go on, and what the service does with
// a result it is not meant to speak is not known. The call actor reads this by
// type assertion, so the session must not satisfy the interface.
func TestGeminiDoesNotAnswerToolCallsQuietly(t *testing.T) {
	var session any = (*Session)(nil)
	if _, ok := session.(provider.QuietToolAnswerer); ok {
		t.Fatal("gemini implements provider.QuietToolAnswerer; the rule is meant to be off until probed")
	}
}

// Holding speech until its words are known needs a provider whose client can
// switch off the server's reaction to speech (Profile.ControlsInterruption).
// This service cuts the model itself when the caller speaks, with no way to turn
// that off, so the pair of verbs is not offered.
func TestGeminiDoesNotControlTheCallersTurn(t *testing.T) {
	var session any = (*Session)(nil)
	if _, ok := session.(provider.CallerTurnController); ok {
		t.Fatal("gemini implements provider.CallerTurnController; the service answers the caller itself")
	}
}

// It does say what its upgrade was answered with, to aicc doctor.
func TestGeminiReportsItsHandshake(t *testing.T) {
	var session any = (*Session)(nil)
	if _, ok := session.(provider.HandshakeReporter); !ok {
		t.Fatal("gemini does not implement provider.HandshakeReporter")
	}
}
