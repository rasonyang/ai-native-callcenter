// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"strings"
	"testing"
	"unicode"
)

// normalizeDirectionWords is how the session reads a turn's words before it
// looks for a marker (aicall's appendToolTalkNorm): letters and digits,
// lower-cased, full-width ASCII folded. Kept identical to it; aicall's own test
// holds the markers to the real directions through the session's function.
func normalizeDirectionWords(text string) string {
	var b strings.Builder
	for _, r := range text {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func containsDirectionMarker(text string) (string, bool) {
	norm := normalizeDirectionWords(text)
	for _, marker := range directionMarkers {
		if m := normalizeDirectionWords(marker); strings.Contains(norm, m) {
			return marker, true
		}
	}
	return "", false
}

// Every direction the say-exactly family can produce carries a marker, and
// starts with one, so the session can cut a turn at the direction's start.
func TestEveryDirectionCarriesAMarker(t *testing.T) {
	lines := map[string]string{
		"zh": "您好，您的订单已经发货，请注意查收。",
		"en": "Hello, your order has shipped, please watch for it.",
	}
	for language, line := range lines {
		directions := map[string]string{
			"SayExactly":                        SayExactly(line, language),
			"sayExactlyWithoutTools":            sayExactlyWithoutTools(line, language),
			"sayExactlyAfterCall":               sayExactlyAfterCall(line, []string{"lookup_order"}, language, false),
			"sayExactlyAfterCall running":       sayExactlyAfterCall(line, []string{"lookup_order"}, language, true),
			"sayExactlyAfterCall two tools":     sayExactlyAfterCall(line, []string{"lookup_order", "hangup"}, language, false),
			"sayExactlyAfterCall two tools run": sayExactlyAfterCall(line, []string{"lookup_order", "hangup"}, language, true),
		}
		for name, direction := range directions {
			if _, ok := containsDirectionMarker(direction); !ok {
				t.Errorf("%s (%s) carries no marker: %q", name, language, direction)
			}
			// It begins with one: the direction's first words are a marker's.
			head := normalizeDirectionWords(direction)
			isHead := false
			for _, marker := range directionMarkers {
				if strings.HasPrefix(head, normalizeDirectionWords(marker)) {
					isHead = true
				}
			}
			if !isHead {
				t.Errorf("%s (%s) does not begin with a marker: %q", name, language, direction)
			}
		}
	}
	// A language other than zh gets the English direction.
	if _, ok := containsDirectionMarker(SayExactly("x", "fr")); !ok {
		t.Error("the default-language direction carries no marker")
	}
}

// A marker is long enough, and ordinary replies and lines do not carry one.
func TestDirectionMarkersAreSpecific(t *testing.T) {
	for _, marker := range directionMarkers {
		if n := len([]rune(normalizeDirectionWords(marker))); n < 8 {
			t.Errorf("marker %q is too short (%d letters) to be specific", marker, n)
		}
	}
	for _, ordinary := range []string{
		"好的，我马上为您处理，请稍等。",
		"这一轮活动只做一件事：抽奖。",
		"我帮您查询一下，请稍等。",
		"Sure, I will look that up for you right away.",
		"Let me say this clearly: your order has shipped.",
		"That is all, I have nothing else to add.",
		"当前环节：确认地址",
	} {
		if marker, ok := containsDirectionMarker(ordinary); ok {
			t.Errorf("an ordinary reply %q carries marker %q", ordinary, marker)
		}
	}
}

func TestDirectionMarkersReturnsACopy(t *testing.T) {
	got := DirectionMarkers()
	if len(got) != len(directionMarkers) {
		t.Fatalf("got %d markers, want %d", len(got), len(directionMarkers))
	}
	got[0] = "changed"
	if directionMarkers[0] == "changed" {
		t.Error("the caller changed the package's markers")
	}
}
