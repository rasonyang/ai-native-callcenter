// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"strings"
	"testing"
)

// collectingNumberFlow asks for a number; field is what the phase declares.
func collectingNumberFlow(field string) string {
	return `{
	"id": "collecting", "specVersion": "v2", "initialNode": "ask",
	"global": {"persona": "p", "maxTurnsWithoutTool": 10, "closingTarget": "bye"},
	"nodes": {
		"ask": {"instruction": "Ask for the number.", ` + field + `
			"transitions": [{"on": "NO_INPUT", "condition": {"slot": "noInput.count", "op": "GTE", "value": 2}, "target": "bye"}]},
		"bye": {"instruction": "Close.", "announce": "Goodbye.", "isTerminal": true}
	}
}`
}

// spell has the caller say pieces of a number, each answered without a tool.
func spell(e *Engine, pieces int) (movedTo string) {
	for range pieces {
		e.OnCallerSpoke("零")
		e.OnBotTurnDone(false, false)
		if to := e.CloseAtTurnsWithoutToolWall(); to != "" {
			return to
		}
	}
	return ""
}

// #220: a caller who spells a number gets a reply with no tool call to each
// piece, and the wall closed the call on them.
func TestSpellingANumberDoesNotReachTheWall(t *testing.T) {
	e := testEngineFor(t, collectingNumberFlow(`"isCollectingNumber": true,`), "zh")
	if to := spell(e, 12); to != "" || e.NodeID() != "ask" {
		t.Fatalf("the call moved to %q while the number was spelled", to)
	}
	// It still ends: silence is counted as anywhere.
	e.OnNoInput()
	if to := e.OnNoInput(); to != "bye" {
		t.Errorf("two silences moved the call to %q, want bye", to)
	}
}

func TestTheTimeLimitClosesAPhaseCollectingANumber(t *testing.T) {
	e := testEngineFor(t, collectingNumberFlow(`"isCollectingNumber": true,`), "zh")
	spell(e, 12)
	if to := e.CloseAtSessionLimit(); to != "bye" {
		t.Errorf("the time limit moved the call to %q, want bye", to)
	}
}

// Control: a phase without the field is closed at the eleventh reply, as ever.
func TestAPhaseNotCollectingANumberIsClosedByTheWall(t *testing.T) {
	e := testEngineFor(t, collectingNumberFlow(""), "zh")
	if to := spell(e, 12); to != "bye" {
		t.Errorf("the call moved to %q, want bye", to)
	}
}

func TestATerminalPhaseCannotCollectANumber(t *testing.T) {
	spec := strings.Replace(collectingNumberFlow(""), `"isTerminal": true`, `"isTerminal": true, "isCollectingNumber": true`, 1)
	if _, err := Load([]byte(spec)); err == nil || !strings.Contains(err.Error(), "isCollectingNumber") {
		t.Errorf("Load = %v, want a refusal that names isCollectingNumber", err)
	}
}
