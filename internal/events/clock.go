// SPDX-License-Identifier: Apache-2.0

package events

import "time"

// nowFunc is the clock used to stamp envelopes; tests replace it.
var nowFunc = func() time.Time { return time.Now().UTC() }

// timer is the part of a scheduled expiry the hub uses; *time.Timer satisfies
// it, and tests replace the clock with one whose timers advance by hand.
type timer interface {
	Stop() bool
}

// clock is the hub's source of time and expiry timers.
type clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) timer
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) AfterFunc(d time.Duration, f func()) timer { return time.AfterFunc(d, f) }
