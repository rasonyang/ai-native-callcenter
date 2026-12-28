// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
)

//	AICC_LIVE_PROVIDER_TEST=1 go test -count=1 -run 'TestLiveQwen(LineWithNoCaller)' -v ./internal/provider/
//
// A call whose callee has said nothing holds one caller message, the opening's
// direction, and the client deletes it when the opening's turn ends (W-Q11).

// TestLiveQwenLineWithNoCallerMessageCarriesItsDirection drives the client, one
// session. The opening is said and its direction deleted, so the call holds no
// caller message (holdsUserItem false). A line asked for by SpeakText then has
// a turn with audio whose transcript is the line, so the client sent its
// direction as a temporary caller message; the direction is gone after the
// turn, so the tracker is false again. Once the caller speaks it holds one.
func TestLiveQwenLineWithNoCallerMessageCarriesItsDirection(t *testing.T) {
	profile := liveProfile(QwenProfile())
	requireLive(t, profile)
	tap := &liveLogTap{}
	input, output := profile.FormatsFor(media.LawMu)
	const opening = "您好，这里是示例宽带客服，请问有什么可以帮您？"
	const line = "请问您还在吗？如果方便，可以简单说一句。"
	c := openLiveCall(t, profile, slog.New(tap), SessionConfig{
		Instructions: "你是一名电话客服。只用简短的中文回答。",
		OpeningText:  opening,
		Language:     "zh",
		Turn:         DefaultTurnDetection(),
		InputFormat:  input,
		OutputFormat: output,
	})
	defer c.close(t)
	c.expectReply(t, "opening")
	waitFor := func(d time.Duration, cond func() bool) bool {
		deadline := time.Now().Add(d)
		for time.Now().Before(deadline) {
			if cond() {
				return true
			}
			time.Sleep(100 * time.Millisecond)
		}
		return cond()
	}
	// The opening's direction is taken out when its turn ends.
	if !waitFor(5*time.Second, func() bool { return !c.session.holdsUserItem() }) {
		t.Fatal("the call holds a caller message before the caller spoke")
	}

	if err := c.session.SpeakText(line, false); err != nil {
		t.Fatalf("speak: %v", err)
	}
	r := c.expectReply(t, "the line")
	if r.audio == 0 {
		t.Errorf("the line's turn carried no audio")
	}
	if !strings.Contains(midNormalize(r.text), midNormalize(line)) {
		t.Errorf("the line was not said as written: %q", r.text)
	}
	if !waitFor(5*time.Second, func() bool { return !c.session.holdsUserItem() }) {
		t.Errorf("the line's temporary direction stayed in the conversation")
	}

	c.say(readMidClip(t, input, "q_hello_zh"))
	if !waitFor(15*time.Second, func() bool { return c.session.holdsUserItem() }) {
		t.Errorf("the client did not see the caller's message")
	}
}
