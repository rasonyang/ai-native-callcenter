# M5 findings — packaging, and what putting it under load revealed

The evidence record for the packaging milestone, in the same role
[`m0-findings.md`](m0-findings.md) plays for M0. Everything here was found by running the thing, not by reading
it.

## 1. The shakedown run found a bug in the product

Under sustained concurrency, about **1% of turns were closed out as "the
provider stopped partway through speaking" while the provider had finished
cleanly**. Fixed; the reasoning is worth keeping because the failed assumption
is a tempting one.

A turn arrives in a burst — fifty audio deltas back to back. The response
watchdog is driven by progress signals sent over a small channel that the read
loop is never allowed to block on, so signals are dropped when the watchdog is
momentarily behind. The comment on that channel promised a dropped signal
"only costs a spurious timeout, never a wrong one". It does not: the
*completion* signal rides in the same burst, and when it is the one dropped,
the timer stays armed on a response that already ended and fires two seconds
later.

The watchdog now reads whether a response is open from state rather than
inferring it from having seen every signal. Verified by re-running the same
load: 51 abandonments before, none after, over 2,403 turns.

Two things about how this was found are worth noting. It only appears under
burst delivery — with deltas paced at real time the rate is exactly zero, which
is why no test had caught it. And it was invisible in production terms: the
caller still heard the audio, and only the turn bookkeeping was wrong, which is
precisely the class of bug that a synthetic run at scale finds and a phone call
does not.

## 2. The shakedown run — what it was, and what it was not

The harness was exercised by running L2's shape for half an hour, with every
call slot recycling its call every few minutes so the run accumulated well over
a thousand complete setups and teardowns, each with its ledger write.

**This was not a benchmark and no figure from it is recorded.** It ran on a
developer laptop alongside whatever else that machine was doing, and its
purpose was to make the harness and the software meet each other under load —
which it did, finding §1. The benchmark campaign is deferred, and
[`../load-tests.md`](../load-tests.md) is its plan. Turning a smoke test into a
published number is how a project acquires a performance claim it never
measured.

What the run is good for is qualitative, and two of those observations are
worth keeping. Every call it placed was answered and none failed, so nothing in
the accept path falls over under sustained concurrency. And goroutines returned
to their starting count after the last call ended, across all those teardowns —
which is the leak question, and its answer does not depend on how fast the
machine was.

### Measuring it wrong first

The first CPU figure looked impossibly high, and was: `ps -o time=` prints
`M:SS.ss` on macOS, and the parser read the minutes field as hours, inflating
everything sixtyfold. A number that surprising is a bug in the measurement
until proven otherwise — worth remembering when the real campaign runs, since
the whole point of it is to trust the numbers.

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
  run whose spurious abandonments (§1) were tearing sessions down anyway, so
  the two may well be related by masking rather than by cause.

The next diagnostic is to log the destination address each generator call is
sending to and correlate it with the UAS's port allocations across a slot
recycling: 500 RTP port pairs serving 200 slots that turn over every four
minutes is the obvious place for a stale peer to hide.

