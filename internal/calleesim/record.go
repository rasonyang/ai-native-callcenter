// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"encoding/json"
	"os"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
)

// Who ended a dialog, and with which request.
const (
	EndedByCaller = "CALLER"
	EndedByCallee = "CALLEE"

	EndedWithBye    = "BYE"
	EndedWithCancel = "CANCEL"
)

// Report is everything the simulator saw, in the order the dialogs began.
//
// Every event is recorded on two clocks. The xxxAt stamps are the wall clock,
// which can step (on Colima the VM's is set from the host every 10 s, issues
// #506 and #515). The xxxMs values beside them are the simulator's monotonic
// clock, which does not: afterInviteMs is a time inside one dialog, and
// afterStartMs places an event on the one timeline every dialog of this
// process shares, counted from the simulator's start. A duration or an order
// is read from the monotonic values; the gap between a monotonic value and the
// matching difference of wall stamps is how a step of the wall clock shows up.
type Report struct {
	// Failed is set when any dialog was unexpected.
	Failed          bool `json:"failed"`
	UnexpectedCount int  `json:"unexpectedCount"`
	// StartedAt is when the simulator started, on the wall clock: the zero of
	// every afterStartMs.
	StartedAt time.Time `json:"startedAt"`
	// AfterStartMs is when this report was taken, on the simulator's
	// monotonic clock: every INVITE that arrived before that moment is in it.
	AfterStartMs float64        `json:"afterStartMs"`
	Dialogs      []DialogRecord `json:"dialogs"`
}

// WriteFile saves the report as indented JSON.
func (r Report) WriteFile(path string) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// DialogRecord is one INVITE's history. Timestamps are UTC wall-clock stamps;
// the monotonic values beside them are described on Report.
type DialogRecord struct {
	CallID string `json:"callId"`
	// Number is the user part of the Request-URI; Attempt counts the dialogs
	// that arrived for it before this one, from zero.
	Number  string `json:"number"`
	Attempt int    `json:"attempt"`
	// IsExpected is false for a number the scenario does not know.
	IsExpected bool   `json:"isExpected"`
	RemoteAddr string `json:"remoteAddr"`

	InviteAt time.Time `json:"inviteAt"`
	// InviteAfterStartMs is InviteAt on the simulator's monotonic timeline:
	// how long after the simulator started the INVITE arrived.
	InviteAfterStartMs float64           `json:"inviteAfterStartMs"`
	RequestURI         string            `json:"requestUri"`
	InviteHeaders      map[string]string `json:"inviteHeaders"`

	Provisionals []ProvisionalRecord `json:"provisionals"`
	Final        *FinalRecord        `json:"final,omitempty"`
	AckAt        *time.Time          `json:"ackAt,omitempty"`
	End          *EndRecord          `json:"end,omitempty"`

	// Codec is the negotiated law (PCMU or PCMA); empty when none was.
	Codec string `json:"codec,omitempty"`
	// UplinkStartedAfterInviteMs is when the simulator began pacing its
	// uplink (the zero of a BURSTS uplink's timings), on the monotonic clock;
	// absent when media never started. No frame of the uplink has left by
	// then.
	UplinkStartedAfterInviteMs *float64 `json:"uplinkStartedAfterInviteMs,omitempty"`
	// UplinkFirstFrameSentAfterInviteMs is when the first frame of the
	// behaviour's uplink was sent (a TONE's or WAV's first frame, a BURSTS
	// uplink's first burst), on the monotonic clock: the time the RTP send
	// loop's tick that sends it took just before its socket write, so it is
	// when the callee's audio left. Absent when none was sent, as for a
	// SILENCE uplink, whose silent frames the RTP session sends by itself.
	UplinkFirstFrameSentAfterInviteMs *float64 `json:"uplinkFirstFrameSentAfterInviteMs,omitempty"`
	// Turns is the record of every turn of a TURNS uplink that started, in
	// order. Absent for the other uplink kinds and before any turn starts.
	Turns []TurnRecord `json:"turns,omitempty"`
	// DownlinkAudioFile is the path of the kept received audio (8 kHz mono
	// 16-bit WAV), as written, present once the file is complete. Absent when
	// the behaviour did not ask for it or the dialog ended before media
	// started.
	DownlinkAudioFile string   `json:"downlinkAudioFile,omitempty"`
	Downlink          Downlink `json:"downlink"`
}

// ProvisionalRecord is a 1xx the simulator sent.
type ProvisionalRecord struct {
	Status        int       `json:"status"`
	SentAt        time.Time `json:"sentAt"`
	HasEarlyMedia bool      `json:"hasEarlyMedia"`
	// AfterInviteMs and AfterStartMs are as on FinalRecord: the monotonic
	// clock's reading, which SentAt minus the dialog's InviteAt can differ
	// from when the wall clock stepped in between.
	AfterInviteMs float64 `json:"afterInviteMs"`
	AfterStartMs  float64 `json:"afterStartMs"`
}

// FinalRecord is the final response to the INVITE.
type FinalRecord struct {
	Status int       `json:"status"`
	SentAt time.Time `json:"sentAt"`
	// AfterInviteMs is how long after the INVITE the response was sent, and
	// AfterStartMs how long after the simulator started, both on its monotonic
	// clock. SentAt minus the dialog's InviteAt is the wall clock's reading of
	// the first; the two differ when the wall clock stepped in between.
	AfterInviteMs float64 `json:"afterInviteMs"`
	AfterStartMs  float64 `json:"afterStartMs"`
}

// EndRecord is the request that ended the dialog: a BYE from either side, or
// the caller's CANCEL.
type EndRecord struct {
	Method string    `json:"method"`
	By     string    `json:"by"`
	At     time.Time `json:"at"`
	// AfterInviteMs is how long after the INVITE this request arrived, and
	// AfterStartMs how long after the simulator started, both on its monotonic
	// clock. At minus the dialog's InviteAt is the wall clock's reading of the
	// first; the two differ when the wall clock stepped in between.
	AfterInviteMs float64 `json:"afterInviteMs"`
	AfterStartMs  float64 `json:"afterStartMs"`
}

// Downlink is the audio the caller sent. The measurement itself lives in
// partysim; this type keeps the record's field names and JSON byte for byte.
type Downlink partysim.Downlink

// TurnRecord is one started turn's record.
type TurnRecord = partysim.TurnRecord

// AudioRun is one stretch of audio above silence.
type AudioRun = partysim.AudioRun

// EnergyBucket is the level of the frames received in one window.
type EnergyBucket = partysim.EnergyBucket

// addFrame and addAudio keep the package's measurement entry points while the
// rules live in partysim.
func (d *Downlink) addFrame(sinceInvite time.Duration, rms float64) {
	(*partysim.Downlink)(d).AddFrame(sinceInvite, rms)
}

func (d *Downlink) addAudio(afterInviteMs float64) {
	(*partysim.Downlink)(d).AddAudio(afterInviteMs)
}

func (r *DialogRecord) snapshot() DialogRecord {
	out := *r
	out.InviteHeaders = make(map[string]string, len(r.InviteHeaders))
	for k, v := range r.InviteHeaders {
		out.InviteHeaders[k] = v
	}
	out.Provisionals = append([]ProvisionalRecord{}, r.Provisionals...)
	if r.Turns != nil {
		out.Turns = append([]TurnRecord{}, r.Turns...)
	}
	out.Downlink.Energy = append([]EnergyBucket{}, r.Downlink.Energy...)
	out.Downlink.AudioRuns = append([]AudioRun{}, r.Downlink.AudioRuns...)
	if r.UplinkStartedAfterInviteMs != nil {
		v := *r.UplinkStartedAfterInviteMs
		out.UplinkStartedAfterInviteMs = &v
	}
	if r.Final != nil {
		f := *r.Final
		out.Final = &f
	}
	if r.AckAt != nil {
		a := *r.AckAt
		out.AckAt = &a
	}
	if r.End != nil {
		e := *r.End
		out.End = &e
	}
	if r.Downlink.FirstAudioAfterAnswerMs != nil {
		v := *r.Downlink.FirstAudioAfterAnswerMs
		out.Downlink.FirstAudioAfterAnswerMs = &v
	}
	return out
}
