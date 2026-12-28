# M5 findings — packaging, and what putting it under load revealed

The evidence record for the packaging milestone.

## 5. Open: 6% of calls ended on the dead-media watchdog

> Since #97 the UAS tells two faults apart: `media never started` (no inbound
> packet at all within `FirstMediaTimeout`, 30 s) and `media went dead` (media
> was flowing and stopped for `RTPDeadTimeout`, 5 s). The figures below predate
> that split, so they may include dialogs that never received a packet.

In the final run, 6% of calls were ended by the UAS because no RTP
had arrived on them for around 28 seconds — while the load generator went on
calling `WriteToUDP` on those same calls successfully. Both sides believe they
were behaving; the packets went somewhere neither of them is looking.

What is known:

- Those calls are still counted as answered, and the downlink shortfall the
  generator sees is consistent with exactly those calls losing the tail of
  their audio and nothing else being wrong.
- The generator's hangup is not the cause on its own: a test now holds it to
  hanging calls up, and the UAS reports them ended within milliseconds.
- It is clustered in four minutes of the half-hour rather than spread,
  and it did not appear in the earlier run of the same shape — which was the
  run whose spurious abandonments were tearing sessions down anyway, so
  the two may well be related by masking rather than by cause.

The next diagnostic is to log the destination address each generator call is
sending to and correlate it with the UAS's port allocations across a slot
recycling: 500 RTP port pairs serving 200 slots that turn over every four
minutes is the obvious place for a stale peer to hide.

