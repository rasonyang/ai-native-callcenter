// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
)

// switchInstanceIDCheck compares, at every connect, AICC_INSTANCE_ID with the
// switch's cc-instance-id.
//
// The two are set in two places and have to be the same: rebuilding the waiting
// line skips every caller queued under another name, the switch's own included.
// It only reports: ending the process over it would cost the switch's live
// calls.
type switchInstanceIDCheck struct {
	// readID asks the switch for its configured cc-instance-id.
	readID func() (string, error)
	want   string
	log    *slog.Logger
}

// newSwitchInstanceIDCheck is nil without AICC_INSTANCE_ID: there is nothing to
// compare, so nothing is asked.
func newSwitchInstanceIDCheck(readID func() (string, error), want string, log *slog.Logger) *switchInstanceIDCheck {
	if want == "" {
		return nil
	}
	return &switchInstanceIDCheck{readID: readID, want: want, log: log}
}

// onConnect is the link's connect hook.
func (c *switchInstanceIDCheck) onConnect(ctx context.Context) {
	got, err := c.readID()
	if err != nil {
		c.log.WarnContext(ctx, "cannot read the switch's cc-instance-id, so AICC_INSTANCE_ID was not checked against it",
			"error", err)
		return
	}
	if got != c.want {
		c.log.ErrorContext(ctx, "AICC_INSTANCE_ID differs from the cc-instance-id the switch is configured with (FS_CALLCENTER_INSTANCE_ID on the switch image): the waiting line is rebuilt without the callers queued under another id, so set both to the same value",
			"instanceId", c.want, "switchInstanceId", got)
	}
}
