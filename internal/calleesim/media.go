// SPDX-License-Identifier: Apache-2.0

package calleesim

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/media"
	"github.com/rasonyang/ai-native-callcenter/internal/partysim"
	"github.com/rasonyang/ai-native-callcenter/internal/voice"
)

// startMediaLocked opens the RTP path once, for early media or for the answer,
// whichever comes first. d.mu is held.
func (d *dialog) startMediaLocked(offer *voice.SDPOffer, payloadType int) error {
	if d.rtp != nil {
		return nil
	}
	if offer.Port == 0 || offer.IP == "" {
		return fmt.Errorf("offer has no media address (%q:%d)", offer.IP, offer.Port)
	}
	remote, err := net.ResolveUDPAddr("udp", net.JoinHostPort(offer.IP, fmt.Sprint(offer.Port)))
	if err != nil {
		return err
	}
	session, err := d.s.openRTP(d.law, offer.DTMFPayloadType, remote)
	if err != nil {
		return err
	}
	d.rtp = session
	d.echo = newEchoPath(d.law, d.behaviour.Uplink.Echo, time.Now())
	d.localRTPPort = session.LocalPort
	if d.party != nil {
		d.watchPartyFrames(session)
	} else {
		d.watchFirstUplinkFrame(session)
		if d.behaviour.IsDownlinkKept {
			d.kept = partysim.NewKeptAudio(d.law)
		}
	}

	done := make(chan struct{})
	d.receiveDone = done
	go session.Run()
	go func() {
		defer close(done)
		d.receive(session)
	}()
	go d.feed(session)
	return nil
}

// watchFirstUplinkFrame records when the send loop sends the first frame of the
// behaviour's uplink: when the callee's audio actually left, not when feed
// began to pace it (the session prebuffers before it plays, and a BURSTS
// uplink starts with silence). The session's own silent padding is not that
// frame. The tap runs on the send goroutine, on the tick that sends the frame,
// with the time that tick took just before its socket write. It returns at
// once, as a TxTap must: it never takes d.mu, so it cannot hold the write back
// behind answer() sending the 200. It removes itself after the first frame.
func (d *dialog) watchFirstUplinkFrame(session *voice.RTPSession) {
	session.SetTxTap(func(frame []byte, at time.Time) {
		if frame == nil || !d.echo.isOwnFrame() {
			return
		}
		session.SetTxTap(nil)
		sentMs := monotonicMs(at, d.inviteAt)
		d.uplinkFirstFrameSentMs.CompareAndSwap(nil, &sentMs)
	})
}

// watchPartyFrames keeps the tap installed for the whole call: it stamps the
// first uplink frame as watchFirstUplinkFrame does, and tells the party every
// non-nil frame that leaves, so each turn records when its first and last
// frame were sent. Like watchFirstUplinkFrame it runs on the send goroutine,
// returns at once and never takes d.mu; the party's own mutex is safe here
// because nothing holds it across a socket write or d.mu.
func (d *dialog) watchPartyFrames(session *voice.RTPSession) {
	party := d.party
	session.SetTxTap(func(frame []byte, at time.Time) {
		if frame == nil || !d.echo.isOwnFrame() {
			return
		}
		sentMs := monotonicMs(at, d.inviteAt)
		d.uplinkFirstFrameSentMs.CompareAndSwap(nil, &sentMs)
		party.FrameSent(at)
	})
}

// openRTP binds a media port, within the configured range when there is one.
func (s *Server) openRTP(law media.Law, dtmfPayloadType int, remote *net.UDPAddr) (*voice.RTPSession, error) {
	if s.cfg.RTPPortMin <= 0 {
		session := voice.NewRTPSession(0, law, dtmfPayloadType, s.log)
		return session, session.Start(remote)
	}
	var last error
	for port := s.cfg.RTPPortMin; port <= s.cfg.RTPPortMax; port += 2 {
		session := voice.NewRTPSession(port, law, dtmfPayloadType, s.log)
		if last = session.Start(remote); last == nil {
			return session, nil
		}
	}
	return nil, fmt.Errorf("no free rtp port in %d-%d: %w", s.cfg.RTPPortMin, s.cfg.RTPPortMax, last)
}

// sdpLocked is the answer carried by the 183 with early media and the 200 OK,
// the same in both so the media path does not move.
func (d *dialog) sdpLocked(payloadType int, offer *voice.SDPOffer) string {
	return voice.BuildSDPAnswer(d.localIP, d.localRTPPort, uint32(d.rec.InviteAt.Unix()),
		d.law, payloadType, offer.DTMFPayloadType)
}

// receive measures the caller's audio until the dialog ends. For a TURNS
// uplink the party measures it and drives the turns; the simulator still
// notes the first audio after the answer, which only it can place.
func (d *dialog) receive(session *voice.RTPSession) {
	party := d.party
	for {
		select {
		case <-d.ctx.Done():
			return
		case frame := <-session.Frames():
			at := time.Now()
			d.echo.hear(frame, at)
			if party != nil {
				rms := partysim.FrameRMS(d.law, frame)
				party.Hear(frame, at)
				media.PutBytes(frame)
				if rms > partysim.SilenceRMS {
					d.noteFirstAudio(at)
				}
				continue
			}
			rms := frameRMS(d.law, frame)
			stamp := monotonicMs(at, d.inviteAt)
			d.mu.Lock()
			if d.kept != nil {
				d.kept.AddFrame(frame, stamp)
			}
			media.PutBytes(frame)
			d.rec.Downlink.addFrame(at.Sub(d.rec.InviteAt), rms)
			if rms > silenceRMS {
				d.rec.Downlink.addAudio(stamp)
			}
			if rms > silenceRMS && !d.answeredAt.IsZero() && d.rec.Downlink.FirstAudioAfterAnswerMs == nil {
				first := float64(at.Sub(d.answeredAt).Microseconds()) / 1000
				d.rec.Downlink.FirstAudioAfterAnswerMs = &first
			}
			d.mu.Unlock()
		}
	}
}

func (d *dialog) noteFirstAudio(at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.answeredAt.IsZero() && d.rec.Downlink.FirstAudioAfterAnswerMs == nil {
		first := float64(at.Sub(d.answeredAt).Microseconds()) / 1000
		d.rec.Downlink.FirstAudioAfterAnswerMs = &first
	}
}

// feed paces the behaviour's uplink onto the session. Silence queues nothing:
// the session sends silent frames by itself when it has none.
func (d *dialog) feed(session *voice.RTPSession) {
	var source audioSource
	started := time.Now()
	d.mu.Lock()
	startMs := monotonicMs(started, d.inviteAt)
	d.rec.UplinkStartedAfterInviteMs = &startMs
	d.mu.Unlock()
	switch d.behaviour.Uplink.Kind {
	case UplinkBursts:
		// Timed on the clock, not by counting ticks: a tick the runtime
		// dropped must not move a burst.
		bursts := newBurstSource(d.law, d.behaviour.Uplink.FrequencyHz, d.behaviour.Uplink.Bursts)
		ticker := time.NewTicker(voice.FrameDuration)
		defer ticker.Stop()
		for {
			select {
			case <-d.ctx.Done():
				return
			case <-ticker.C:
				d.echo.send(session, bursts.frameAt(time.Since(started)), time.Now())
			}
		}
	case UplinkTurns:
		party := d.party
		party.Start(started)
		ticker := time.NewTicker(voice.FrameDuration)
		defer ticker.Stop()
		for {
			select {
			case <-d.ctx.Done():
				return
			case <-ticker.C:
				frame, isHangup := party.Tick(time.Now())
				if isHangup {
					d.hangUpAfterFinal()
					return
				}
				d.echo.send(session, frame, time.Now())
			}
		}
	case UplinkTone:
		source = newToneSource(d.law, d.behaviour.Uplink.FrequencyHz)
	case UplinkWAV:
		source = &pcmSource{law: d.law, samples: d.s.wav[d.behaviour.Uplink.File]}
	default:
		if d.echo == nil {
			return
		}
		source = &pcmSource{law: d.law} // nothing of its own: the echo alone
	}
	ticker := time.NewTicker(voice.FrameDuration)
	defer ticker.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			d.echo.send(session, source.next(), time.Now())
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
