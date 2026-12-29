// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"testing"
)

// invitesAnswered waits for n final responses to the caller's INVITEs, and
// returns them in order.
func invitesAnswered(u *testUAC, n int) []uacResponse {
	u.t.Helper()
	var finals []uacResponse
	eventually(u.t, "the final responses", func() bool {
		finals = nil
		for _, r := range u.all() {
			if r.method == "INVITE" && r.status >= 200 {
				finals = append(finals, r)
			}
		}
		return len(finals) >= n
	})
	return finals
}

// A carrier that refuses the trunk's credentials: the challenge carries its
// header, the INVITE with credentials is a new request of the same call, and
// it is refused with the same status and a fresh nonce, or with a 403. It uses
// one attempt of the number, not two.
func TestAChallengeIsRefusedToWrongCredentials(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		status, refusal, final int
		header                 string
	}{
		{"401 twice", 401, 0, 401, "www-authenticate"},
		{"407 twice", 407, 0, 407, "proxy-authenticate"},
		{"401 then 403", 401, 403, 403, "www-authenticate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
				"1": {{Challenge: &Challenge{Status: tc.status, Username: "trunk", Password: "right", RefusalStatus: tc.refusal}}, {FinalStatus: 486}},
			}), nil)
			uac := newUAC(t, loopback, sim.Addr(), "1")
			uac.invite()
			challenge := invitesAnswered(uac, 1)[0]
			if challenge.status != tc.status {
				t.Fatalf("the first INVITE was answered %d, want %d", challenge.status, tc.status)
			}
			nonce := nonceOf(t, challenge.msg.Headers()[tc.header])
			if rec := only(t, sim.Report()); rec.ChallengeStatus != tc.status || rec.Final != nil || rec.AckAt != nil {
				t.Errorf("after the challenge: challengeStatus %d, final %+v, ack %v; want %d and neither", rec.ChallengeStatus, rec.Final, rec.AckAt, tc.status)
			}

			uac.authenticate(challenge, "trunk", "wrong")
			refused := invitesAnswered(uac, 2)[1]
			if refused.status != tc.final || cseqNumber(refused.msg) != 2 {
				t.Fatalf("the credentials were answered %d to CSeq %q, want %d to the second INVITE", refused.status, refused.msg.CSeq(), tc.final)
			}
			if tc.final == tc.status {
				if again := nonceOf(t, refused.msg.Headers()[tc.header]); again == nonce {
					t.Error("the second challenge repeats the first one's nonce")
				}
			}
			rec := only(t, sim.Report())
			if rec.Final == nil || rec.Final.Status != tc.final || len(rec.Provisionals) != 0 {
				t.Errorf("final %+v, provisionals %v; want %d and none", rec.Final, rec.Provisionals, tc.final)
			}

			next := newUAC(t, loopback, sim.Addr(), "1")
			next.invite()
			if final := next.waitFinal(); final.status != 486 {
				t.Errorf("the INVITE with credentials used up attempt 1's behaviour: final %d", final.status)
			}
		})
	}
}

// The right credentials get the rest of the behaviour, and the call is acked
// and ended as any other.
func TestAChallengeIsPassedWithTheRightCredentials(t *testing.T) {
	for _, status := range []int{401, 407} {
		sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
			"1": {{Challenge: &Challenge{Status: status, Username: "trunk", Password: "right"},
				Provisionals: []Provisional{{Status: 180}}, FinalAfterMs: 50, ByeAfterMs: intp(50)}},
		}), nil)
		uac := newUAC(t, loopback, sim.Addr(), "1")
		uac.invite()
		uac.authenticate(invitesAnswered(uac, 1)[0], "trunk", "right")
		if final := invitesAnswered(uac, 2)[1]; final.status != 200 {
			t.Fatalf("%d: the right credentials were answered %d", status, final.status)
		}
		eventually(t, "the callee's BYE", func() bool { return uac.byeCount() == 1 })
		rec := only(t, sim.Report())
		if rec.ChallengeStatus != status || rec.Final == nil || rec.Final.Status != 200 || rec.AckAt == nil ||
			!equalInts(provisionalStatuses(rec), []int{180}) || rec.End == nil || rec.End.By != EndedByCallee {
			t.Errorf("%d: record = %+v", status, rec)
		}
	}
}

// A retransmission has the CSeq of an INVITE already answered: the same
// response goes out again, the same nonce included, and nothing new begins.
func TestARetransmittedInviteOfAChallengedCallGetsTheSameAnswer(t *testing.T) {
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
		"1": {{Challenge: &Challenge{Status: 401, Username: "trunk", Password: "right"}}},
	}), nil)
	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.invite()
	uac.invite()
	finals := invitesAnswered(uac, 2)
	first := nonceOf(t, finals[0].msg.Headers()["www-authenticate"])
	if finals[1].status != 401 || nonceOf(t, finals[1].msg.Headers()["www-authenticate"]) != first {
		t.Fatalf("the first INVITE's retransmission was answered %d with another challenge", finals[1].status)
	}

	credentials := uac.authenticate(finals[0], "trunk", "wrong")
	refused := invitesAnswered(uac, 3)[2]
	uac.inviteWith(credentials)
	again := invitesAnswered(uac, 4)[3]
	want := nonceOf(t, refused.msg.Headers()["www-authenticate"])
	if again.status != 401 || cseqNumber(again.msg) != 2 || nonceOf(t, again.msg.Headers()["www-authenticate"]) != want {
		t.Errorf("the second INVITE's retransmission was answered %d to CSeq %q with another challenge", again.status, again.msg.CSeq())
	}
	only(t, sim.Report())
}

// The ACK of the challenge is not the ACK of the 200: a 200 nobody
// acknowledged is still sent again.
func TestTheAckOfAChallengeDoesNotAcknowledgeTheAnswer(t *testing.T) {
	sim := startSim(t, loopback, scenarioOf(t, map[string][]Behaviour{
		"1": {{Challenge: &Challenge{Status: 401, Username: "trunk", Password: "right"}}},
	}), nil)
	uac := newUAC(t, loopback, sim.Addr(), "1")
	uac.noAck = true // the 200's only
	uac.invite()
	uac.authenticate(invitesAnswered(uac, 1)[0], "trunk", "right")
	for _, final := range invitesAnswered(uac, 3)[1:] {
		if final.status != 200 {
			t.Fatalf("final = %d, want the 200 repeated", final.status)
		}
	}
}
