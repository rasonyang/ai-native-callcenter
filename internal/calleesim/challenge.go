// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"crypto/md5"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

const authRealm = "calleesim"

var (
	digestURI      = regexp.MustCompile(`\buri="([^"]*)"`)
	digestResponse = regexp.MustCompile(`\bresponse="([^"]*)"`)
)

// Refusal is the final status of the wrong credentials, with the default
// applied.
func (c *Challenge) Refusal() int {
	if c.RefusalStatus == 0 {
		return c.Status
	}
	return c.RefusalStatus
}

// header is the challenge header line for a nonce.
func (c *Challenge) header(nonce string) string {
	name := "WWW-Authenticate"
	if c.Status == 407 {
		name = "Proxy-Authenticate"
	}
	return fmt.Sprintf("%s: Digest realm=%q, nonce=%q, algorithm=MD5\r\n", name, authRealm, nonce)
}

// accepts reports whether the INVITE carries the challenge's credentials: the
// digest of RFC 2617 without a qop, over this nonce.
func (c *Challenge) accepts(invite *voice.SIPMessage, nonce string) bool {
	name := "authorization"
	if c.Status == 407 {
		name = "proxy-authorization"
	}
	credentials := invite.Headers()[name]
	uri, response := digestURI.FindStringSubmatch(credentials), digestResponse.FindStringSubmatch(credentials)
	if uri == nil || response == nil {
		return false
	}
	return response[1] == digest(c.Username, c.Password, nonce, uri[1])
}

func digest(username, password, nonce, uri string) string {
	hash := func(parts ...string) string { return fmt.Sprintf("%x", md5.Sum([]byte(strings.Join(parts, ":")))) }
	return hash(hash(username, authRealm, password), nonce, hash("INVITE", uri))
}

// challenge answers the dialog's first INVITE with the behaviour's challenge.
func (d *dialog) challenge() {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.behaviour.Challenge
	d.nonce = randomHex(16)
	d.rec.ChallengeStatus = c.Status
	d.lastResponse = d.invite.Response(fmt.Sprintf("%d %s", c.Status, reasonFor(c.Status)), d.toTag, "", c.header(d.nonce), nil)
	d.s.send(d.from, d.lastResponse)
}

// onCredentials takes the INVITE that answers a dialog's open challenge: the
// same Call-ID with a later CSeq. Any other INVITE is a retransmission, and
// it returns false.
func (s *Server) onCredentials(d *dialog, msg *voice.SIPMessage) bool {
	d.mu.Lock()
	if d.nonce == "" || cseqNumber(msg) <= cseqNumber(d.invite) {
		d.mu.Unlock()
		return false
	}
	c := d.behaviour.Challenge
	accepted := c.accepts(msg, d.nonce)
	d.invite, d.nonce = msg, ""
	d.ringing = true
	d.mu.Unlock()

	if accepted {
		s.play(d, true)
		return true
	}
	status, extra := c.Refusal(), ""
	if status == c.Status {
		extra = c.header(randomHex(16))
	}
	d.finalResponse(status, fmt.Sprintf("%d %s", status, reasonFor(status)), extra)
	return true
}

// cseqNumber is the number of a CSeq header, zero when it has none.
func cseqNumber(msg *voice.SIPMessage) int {
	number, _, _ := strings.Cut(msg.CSeq(), " ")
	n, _ := strconv.Atoi(number)
	return n
}
