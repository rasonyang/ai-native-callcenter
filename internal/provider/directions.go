// SPDX-License-Identifier: Apache-2.0

package provider

// Directions are the instructions a client puts to a model to have it say a
// line as written (SayExactly, sayExactlyWithoutTools, sayExactlyAfterCall). A
// model sometimes reads one aloud instead of obeying it (#797): on a live qwen
// call the callee heard the whole of it. The session recognises such a turn by
// the direction's own wording, so the wording is kept here, beside the
// functions that write it, and a test holds every direction they can produce to
// it: a rewording that no marker matches fails the build instead of slipping
// past the session's guard.

// directionMarkers are phrases of the directions, long and meta enough that no
// ordinary reply of a call contains them. They are matched after the session's
// normalization of a turn's words (letters and digits, lower-cased, full-width
// folded: aicall's appendToolTalkNorm), so punctuation and spacing here are
// for the reader. Each direction, in each language and form, contains at least
// one, and it begins with one, so a turn that read a direction aloud can be cut
// at the marker's start.
var directionMarkers = []string{
	// Chinese.
	"请一字不差地说出下面这句话",
	"这一轮只做一件事",
	"上一轮你没有说下面这句话",
	"不要添加任何其它内容",
	"下面这句话提到的事已经在运行",
	// English.
	"Say exactly this, word for word",
	"This turn does one thing only",
	"Last turn you called",
	"add nothing else",
	"Whatever the sentence below mentions is already running",
}

// DirectionMarkers returns the wording markers of the say-exactly directions,
// as written (not normalized). The caller may keep and change the slice.
func DirectionMarkers() []string {
	return append([]string(nil), directionMarkers...)
}
