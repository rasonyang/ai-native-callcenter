// SPDX-License-Identifier: Apache-2.0

package aicall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
	"github.com/rasonyang/ai-native-callcenter/internal/provider"
)

// captureInstructionsModel keeps the session configuration the orchestrator
// opens the model with, then ends the start.
type captureInstructionsModel struct {
	*fakeModel
	got chan<- provider.SessionConfig
}

func (m *captureInstructionsModel) Start(_ context.Context, cfg provider.SessionConfig) error {
	m.got <- cfg
	return errors.New("captured")
}

// The session is opened with the date rule rendered in the configured
// deployment zone: not UTC and not the host's zone (#153).
func TestTheSessionOpensWithTheDateInTheConfiguredZone(t *testing.T) {
	spec, err := flow.Load([]byte(claimsFlow))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	utcDate := now.UTC().Format("2006-01-02")
	hostDate := now.Local().Format("2006-01-02")
	var zone *time.Location
	var local time.Time
	for offset := -12; offset <= 14; offset++ {
		loc := time.FixedZone(fmt.Sprintf("Test/UTC%+03d", offset), offset*3600)
		cand := now.In(loc)
		// Stay away from the zone's midnight so the date cannot turn over
		// while the call starts.
		if cand.Hour() < 1 || cand.Hour() > 22 {
			continue
		}
		d := cand.Format("2006-01-02")
		if d == utcDate || d == hostDate {
			continue
		}
		zone, local = loc, cand
		break
	}
	if zone == nil {
		t.Fatal("no fixed offset differs from both UTC and the host date right now")
	}

	got := make(chan provider.SessionConfig, 1)
	exit := startExit{
		name: "capture the session config",
		sessions: func(provider.Profile, *slog.Logger) (provider.VoiceSession, error) {
			return &captureInstructionsModel{fakeModel: newFakeModel(), got: got}, nil
		},
	}
	rig := newStartRig(t, exit, spec)
	rig.o.cfg.TimeZone = zone
	if err := rig.o.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rig.o.Stop)

	callID := uuid.Must(uuid.NewV7())
	extra := "X-Aicc-Did: " + didWithQueue + "\r\n" +
		"X-Aicc-Channel-Id: chan-1\r\n" +
		"X-AICC-Call-ID: " + callID.String() + "\r\n" +
		"X-Aicc-Language: en\r\n"
	sendInviteWith(t, rig.o.uas.LocalPort(), "sip-"+callID.String(), extra)

	var cfg provider.SessionConfig
	select {
	case cfg = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the session was never opened")
	}
	want := fmt.Sprintf("Today is %s, %d %s %d (time zone %s).",
		local.Weekday(), local.Day(), local.Month(), local.Year(), zone.String())
	if !strings.Contains(cfg.Instructions, want) {
		t.Errorf("instructions lack %q:\n%s", want, cfg.Instructions)
	}
	utc := now.UTC()
	utcPhrase := fmt.Sprintf("Today is %s, %d %s %d (time zone UTC).",
		utc.Weekday(), utc.Day(), utc.Month(), utc.Year())
	if strings.Contains(cfg.Instructions, utcPhrase) {
		t.Errorf("instructions use UTC's date instead of the configured zone:\n%s", cfg.Instructions)
	}
	host := now.In(time.Local)
	hostPhrase := fmt.Sprintf("Today is %s, %d %s %d (time zone %s).",
		host.Weekday(), host.Day(), host.Month(), host.Year(), time.Local.String())
	if strings.Contains(cfg.Instructions, hostPhrase) {
		t.Errorf("instructions use the host's date instead of the configured zone:\n%s", cfg.Instructions)
	}
}
