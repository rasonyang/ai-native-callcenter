// SPDX-License-Identifier: Apache-2.0

package flow

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

const callerFirstFlow = `{
  "id": "caller_first", "specVersion": "v2", "initialNode": "open",
  "global": {"persona": "p"%s},
  "nodes": {
    "open": {"instruction": "Greet.", "announce": "Hello.", "isTerminal": true}
  }
}`

func callerFirstSpec(t *testing.T, global string) *Spec {
	t.Helper()
	spec, err := Load([]byte(strings.Replace(callerFirstFlow, "%s", global, 1)))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return spec
}

func TestAFlowCanAskTheBotToListenFirst(t *testing.T) {
	t.Parallel()
	if !callerFirstSpec(t, `, "isCallerFirst": true`).Global.IsCallerFirst {
		t.Error("global.isCallerFirst = false for a flow that declares it")
	}
	if callerFirstSpec(t, "").Global.IsCallerFirst {
		t.Error("global.isCallerFirst = true for a flow that does not declare it")
	}
	if callerFirstSpec(t, `, "isCallerFirst": false`).Global.IsCallerFirst {
		t.Error("global.isCallerFirst = true for a flow that declares false")
	}
}

func TestIsCallerFirstIsKnownToTheUnknownFieldCheck(t *testing.T) {
	t.Parallel()
	doc := strings.Replace(callerFirstFlow, "%s", `, "isCallerFirst": true`, 1)
	if found := unknownFields([]byte(doc)); len(found) != 0 {
		t.Errorf("isCallerFirst reported as unknown: %v", found)
	}
	found := unknownFields([]byte(strings.Replace(doc, "isCallerFirst", "isCallFirst", 1)))
	if len(found) != 1 || found[0].Suggestion != "isCallerFirst" {
		t.Errorf("a near miss = %v, want one suggesting isCallerFirst", found)
	}
}

func TestCallerFirstWaitDefaultsAndAcceptsTheBounds(t *testing.T) {
	t.Parallel()
	if got := callerFirstSpec(t, `, "isCallerFirst": true`).Global.CallerFirstWait(); got != DefaultCallerFirstWaitMs*time.Millisecond {
		t.Errorf("absent global.callerFirstWaitMs = %v, want %d ms", got, DefaultCallerFirstWaitMs)
	}
	if got := callerFirstSpec(t, ``).Global.CallerFirstWait(); got != DefaultCallerFirstWaitMs*time.Millisecond {
		t.Errorf("global.callerFirstWaitMs without isCallerFirst = %v, want the default", got)
	}
	for _, ms := range []int{MinCallerFirstWaitMs, 1200, 2000, MaxCallerFirstWaitMs} {
		spec := callerFirstSpec(t, `, "isCallerFirst": true, "callerFirstWaitMs": `+strconv.Itoa(ms))
		if spec.Global.CallerFirstWaitMs == nil || *spec.Global.CallerFirstWaitMs != ms {
			t.Fatalf("global.callerFirstWaitMs = %v, want %d", spec.Global.CallerFirstWaitMs, ms)
		}
		if got := spec.Global.CallerFirstWait(); got != time.Duration(ms)*time.Millisecond {
			t.Errorf("global.callerFirstWaitMs %d resolved to %v", ms, got)
		}
	}
}

func TestCallerFirstWaitIsRefusedOutOfRangeAndWithoutCallerFirst(t *testing.T) {
	t.Parallel()
	problemsOf := func(global string) []string {
		_, err := Load([]byte(strings.Replace(callerFirstFlow, "%s", global, 1)))
		if err == nil {
			t.Fatalf("load accepted %s", global)
		}
		var invalid *ValidationError
		if !errors.As(err, &invalid) {
			t.Fatalf("load error = %T %v, want *ValidationError", err, err)
		}
		return invalid.Problems
	}
	hasRange := func(p string) bool {
		return strings.Contains(p, "global.callerFirstWaitMs") &&
			strings.Contains(p, strconv.Itoa(MinCallerFirstWaitMs)) &&
			strings.Contains(p, strconv.Itoa(MaxCallerFirstWaitMs))
	}
	for _, ms := range []int{MinCallerFirstWaitMs - 1, MaxCallerFirstWaitMs + 1, 0, -1} {
		problems := problemsOf(`,"isCallerFirst": true, "callerFirstWaitMs": ` + strconv.Itoa(ms))
		if len(problems) != 1 || !hasRange(problems[0]) {
			t.Errorf("global.callerFirstWaitMs %d: problems = %q, want one naming the field and the range", ms, problems)
		}
	}
	for _, global := range []string{
		`,"callerFirstWaitMs": 1200`,
		`,"isCallerFirst": false, "callerFirstWaitMs": 1200`,
	} {
		problems := problemsOf(global)
		if len(problems) != 1 || !hasRange(problems[0]) {
			t.Errorf("%s: problems = %q, want one naming the field and the range", global, problems)
		}
	}
	// A valid flow with the field loads on a DID that serves inbound calls too:
	// the load checks only the field's own range and isCallerFirst, not the
	// number's direction (inbound ignores both).
	if spec := callerFirstSpec(t, `, "isCallerFirst": true, "callerFirstWaitMs": 1200`); spec.Global.CallerFirstWait() != 1200*time.Millisecond {
		t.Errorf("a valid flow with the field resolved to %v", spec.Global.CallerFirstWait())
	}
}

func TestCallerFirstWaitMsIsKnownToTheUnknownFieldCheck(t *testing.T) {
	t.Parallel()
	doc := strings.Replace(callerFirstFlow, "%s", `, "isCallerFirst": true, "callerFirstWaitMs": 1200`, 1)
	if found := unknownFields([]byte(doc)); len(found) != 0 {
		t.Errorf("callerFirstWaitMs reported as unknown: %v", found)
	}
	found := unknownFields([]byte(strings.Replace(doc, "callerFirstWaitMs", "callerFirstWait", 1)))
	if len(found) != 1 || found[0].Suggestion != "callerFirstWaitMs" {
		t.Errorf("a near miss = %v, want one suggesting callerFirstWaitMs", found)
	}
}
