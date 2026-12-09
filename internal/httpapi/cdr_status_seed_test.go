// SPDX-License-Identifier: Apache-2.0

package httpapi

// The demo history is read the way an integration reads the ledger: GET
// /cdrs filtered by status, and GET /reports/overview over the same window.
// A call the bot answered that nobody the caller waited for took is NO_ANSWER
// with its missedReason (#809, owner decision A), in the seed as in the live
// assembler, so no seeded row is ANSWERED with a missedReason and the two
// endpoints count the same calls.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/seed"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// seededCDR is what this test reads of a listed call.
type seededCDR struct {
	CallID       string     `json:"callId"`
	Status       string     `json:"status"`
	MissedReason string     `json:"missedReason"`
	AnsweredAt   *time.Time `json:"answeredAt"`
	BotSec       int        `json:"botSec"`
	Tech         struct {
		IsSeeded bool `json:"isSeeded"`
	} `json:"tech"`
}

func TestTheSeededHistoryAgreesWithTheReportsByStatus(t *testing.T) {
	f := newFixtureWithStore(t, func(st *store.Store, _ *Deps) {
		if err := seed.Demo(context.Background(), st, slog.New(slog.NewTextHandler(io.Discard, nil)), seedPassword); err != nil {
			t.Fatalf("seed the demo: %v", err)
		}
	})
	admin := f.signIn("admin")

	now := time.Now().UTC()
	window := url.Values{
		"from": {now.AddDate(0, 0, -8).Format(time.RFC3339)},
		"to":   {now.Add(time.Hour).Format(time.RFC3339)},
	}

	// Every row of one status, page by page.
	list := func(status string) (rows []seededCDR, total int) {
		t.Helper()
		for offset := 0; ; offset += 200 {
			q := url.Values{"limit": {"200"}, "offset": {strconv.Itoa(offset)}}
			for k, v := range window {
				q[k] = v
			}
			if status != "" {
				q.Set("status", status)
			}
			r := f.do(call{method: http.MethodGet, path: "/cdrs?" + q.Encode(), cookie: admin})
			if r.status != http.StatusOK {
				t.Fatalf("GET /cdrs?%s: %d %s", q.Encode(), r.status, r.body)
			}
			var page struct {
				Items []seededCDR `json:"items"`
				Total int         `json:"total"`
			}
			if err := json.Unmarshal(r.body, &page); err != nil {
				t.Fatalf("decode /cdrs: %v", err)
			}
			rows, total = append(rows, page.Items...), page.Total
			if len(page.Items) < 200 {
				return rows, total
			}
		}
	}

	all, total := list("")
	answered, answeredTotal := list("ANSWERED")
	noAnswer, noAnswerTotal := list("NO_ANSWER")
	if total == 0 || len(all) != total {
		t.Fatalf("read %d of %d seeded calls", len(all), total)
	}
	for _, cdr := range all {
		if !cdr.Tech.IsSeeded {
			t.Fatalf("call %s is not a seeded one", cdr.CallID)
		}
	}

	r := f.do(call{method: http.MethodGet, path: "/reports/overview?" + window.Encode(), cookie: admin})
	if r.status != http.StatusOK {
		t.Fatalf("GET /reports/overview: %d %s", r.status, r.body)
	}
	var overview struct {
		TotalCalls     int `json:"totalCalls"`
		AnsweredCalls  int `json:"answeredCalls"`
		AbandonedCalls int `json:"abandonedCalls"`
	}
	if err := json.Unmarshal(r.body, &overview); err != nil {
		t.Fatalf("decode overview: %v", err)
	}

	if overview.TotalCalls != total {
		t.Errorf("overview totalCalls = %d, /cdrs total = %d", overview.TotalCalls, total)
	}
	if overview.AnsweredCalls != answeredTotal || len(answered) != answeredTotal {
		t.Errorf("overview answeredCalls = %d, /cdrs?status=ANSWERED total = %d (%d read)",
			overview.AnsweredCalls, answeredTotal, len(answered))
	}

	for _, cdr := range answered {
		if cdr.MissedReason != "" {
			t.Errorf("call %s is ANSWERED with missedReason %s; nobody the caller waited for took it, "+
				"so it is NO_ANSWER", cdr.CallID, cdr.MissedReason)
		}
	}
	abandons := map[string]bool{"SHORT_ABANDONED": true, "ABANDONED_RINGING": true, "ABANDONED_WAITING": true}
	abandoned := 0
	for _, cdr := range all {
		if abandons[cdr.MissedReason] {
			abandoned++
		}
	}
	if overview.AbandonedCalls != abandoned {
		t.Errorf("overview abandonedCalls = %d, /cdrs rows with an abandon reason = %d",
			overview.AbandonedCalls, abandoned)
	}

	// The seed's NO_ANSWER rows are its callers who gave up in a queue after
	// the bot had answered them: the reason is on the row, and so are the
	// bot's answer and its seconds.
	if noAnswerTotal == 0 || len(noAnswer) != noAnswerTotal {
		t.Fatalf("read %d of %d NO_ANSWER calls; the seed has callers who gave up in a queue",
			len(noAnswer), noAnswerTotal)
	}
	for _, cdr := range noAnswer {
		if !abandons[cdr.MissedReason] || cdr.AnsweredAt == nil || cdr.BotSec == 0 {
			t.Errorf("call %s: NO_ANSWER with missedReason %q, answeredAt %v, botSec %d; "+
				"want an abandon reason with the bot's answer and seconds",
				cdr.CallID, cdr.MissedReason, cdr.AnsweredAt, cdr.BotSec)
		}
	}
	if noAnswerTotal != abandoned {
		t.Errorf("%d NO_ANSWER calls, %d abandoned ones; every seeded abandon is NO_ANSWER",
			noAnswerTotal, abandoned)
	}
}
