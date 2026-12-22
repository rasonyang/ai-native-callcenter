# SPDX-License-Identifier: Apache-2.0
"""The scope map: operation -> scopes, and the derivation of role -> scopes.

This file is a *record of a derivation*, not runtime code. It generated the
contract's security blocks once; the contract has been the source of truth ever
since. It stays in the repository because role -> scopes was not decided by
opinion — it was derived mechanically from who could reach what before scopes
existed — and a derivation is worth nothing unless it can be re-checked and
re-run.

The load-bearing fact: a role guard was a *lower bound*, not a match
(auth.Role.AtLeast compares rank), so requireAgentRole turned nobody away who
held a valid session. The input to the derivation is therefore reachability,
not the guard's label. A role -> scopes map built this way is behaviour-
preserving by construction, and every departure from it is enumerated by the
self-check below.

    python3 docs/auth/scopemap.py     # prints the vocabulary, role -> scopes,
                                      # and every widening and narrowing; exits
                                      # non-zero on a failed check, drift from
                                      # docs/openapi.json included
"""

import json
import sys
from pathlib import Path

CONTRACT = Path(__file__).resolve().parents[1] / "openapi.json"

# The methods a path item holds operations under, as scripts/gen-opsecurity.mjs
# walks them: an operation it enforces is one this check must see.
METHODS = ("get", "put", "post", "delete", "options", "head", "patch", "trace")

# The vocabulary: name -> description, as it appears in the contract x-scopes.
VOCAB = {
    "calls:read:own":   "Read the live calls this subject is a party to. For a key, that is the calls of the agent named in X-AICC-Agent-ID.",
    "calls:read:queue": "Read the live calls of the queues this subject's agent staffs and of every agent staffing one of them, with the AI calls that belong to nobody, and receive their events on the stream. The same set bounds the roster, monitoring and forced sign-out. A subject that also holds calls:read:all is not narrowed. For a key, the agent is the one named in X-AICC-Agent-ID; without it the set is empty.",
    "calls:read:all": "Read every live call on the floor, and receive every call's events on the stream. Widens calls:read:queue. It does not widen calls:read:own, which an operation about the subject's own calls names.",
    "calls:control":    "Drive a call: answer, hold, retrieve, mute, transfer, DTMF, business data, hang up, and the callbacks that promise a call.",
    "calls:create":     "Place a call.",
    "calls:create:ai":  "Start the bot on a number: originate the customer leg and hand whoever answers to the flow published behind the DID. Required in addition to calls:create for kind=AI_OUTBOUND, because one operation carries one scope and this route serves two kinds of call with two different answers — click-to-dial is an agent's own work, starting a bot on a number is an operations decision.",
    "calls:monitor":    "Listen in on, whisper to or barge into a call in progress. Separate from calls:control because it reaches a conversation the subject is not a party to.",
    "agent:read":       "Read this subject's own agent presence and the wrap-up vocabulary.",
    "agent:act":        "Drive this subject's own agent presence: sign in and out, ready, not ready, wrap up.",
    "agent:manage":     "Supervise other agents: read the roster and force one out. Separate from agent:act, which only ever reaches the subject's own agent identity.",
    "contacts:read":    "Read the customer record book.",
    "contacts:write":   "Add, edit and remove customer records.",
    "history:read:own": "Read what happened on this subject's own calls: CDRs, recordings, transcripts and their own day's numbers.",
    "history:read:queue": "Read what happened on the calls of the queues this subject's agent staffs and of every agent staffing one of them, and on the AI calls that belong to nobody: CDRs, exports, queue events, recordings, transcripts and quality reviews. Staffing is today's, also for an older call. Widens history:read:own. A subject that also holds history:read:all is not narrowed.",
    "dnc:read":         "Read the do-not-call list.",
    "dnc:write":        "Add numbers to the do-not-call list and take them off it. Separate from config:write because removing a number is what makes it dialable again, a compliance decision rather than a setting.",
    "testnumbers:read": "Read the list of test numbers.",
    "testnumbers:write": "Add numbers to the list of test numbers and take them off it. Separate from campaigns:write because every entry gives up two protections for that number, the cross-campaign frequency window and the daily dial cap, which exist for customers: a compliance decision rather than a campaign setting.",
    "campaigns:read":   "Read AI outbound campaigns and their contact lists.",
    "campaigns:write":  "Create and change campaigns, start, pause, resume and cancel them, and import contacts. Separate from config:write because starting a campaign places calls to customers.",
    "history:read:all": "Read what happened on every call, whoever took it. Widens history:read:queue and history:read:own rather than replacing them.",
    "reports:read":     "Read the floor's aggregates: overview, per-queue and daily.",
    "quality:review":   "Read and write quality reviews of recorded calls.",
    "queues:reload":    "Reload and unload queues on this instance's switch. It cannot change one, and it is separate from config:write so that a front proxy need not hold that.",
    "config:read":      "Read the platform's configuration: extensions, queues, numbers, flows, webhook subscriptions, accounts and system health.",
    "config:write":     "Change the platform's configuration, and reveal an extension's SIP password.",
    "users:write":      "Create and edit accounts, set roles and reset passwords. Separate from config:write because it is the one path to privilege.",
    "keys:manage":      "Create, disable and revoke API keys.",
    "audit:read":       "Read the audit trail.",
}

# operationId -> (scopes, the rank floor that could reach it before scopes,
#                 whether it has a bearer alternative)
# The floor is a lower bound, not a match: AGENT means anyone holding a session,
# SUPERVISOR and ADMIN likewise, NONE means any authenticated caller.
A, S, D, N, ANON = "AGENT", "SUPERVISOR", "ADMIN", "NONE", "ANON"

OPS = {
    # Authentication itself.
    "login":                    ([], ANON, False),   # anonymous
    "logout":                   ([], N, False),      # a session mechanism: a key has no session to end
    "getMe":                    ([], N, True),       # the bearer alternative answers with the key as subject

    # Agents.
    "getAgentPresence":         (["agent:read"], A, True),
    "getAgentWrapUp":           (["agent:read"], A, True),
    "listDispositions":         (["agent:read"], N, True),
    "listAgents":               (["agent:manage"], S, True),
    "agentLogin":               (["agent:act"], A, True),
    "agentLogout":              (["agent:act"], A, True),
    "agentReady":               (["agent:act"], A, True),
    "agentNotReady":            (["agent:act"], A, True),
    "agentWrapUp":              (["agent:act"], A, True),
    "getAgentSipSession":       (["agent:read"], A, True),
    "createAgentSipSession":     (["agent:act"], A, True),
    "deleteAgentSipSession":     (["agent:act"], A, True),
    "forceLogoutAgent":         (["agent:manage"], S, True),

    # Live calls.
    "listMyCalls":              (["calls:read:own"], A, True),
    "listWaitingCalls":         (["calls:read:own"], A, True),
    "streamEvents":             (["calls:read:own"], N, True),
    "listCalls":                (["calls:read:queue"], S, True),
    "answerCall":               (["calls:control"], A, True),
    "holdCall":                 (["calls:control"], A, True),
    "retrieveCall":             (["calls:control"], A, True),
    "muteCall":                 (["calls:control"], A, True),
    "unmuteCall":               (["calls:control"], A, True),
    "transferCall":             (["calls:control"], A, True),
    "sendCallDTMF":             (["calls:control"], A, True),
    "patchUserData":            (["calls:control"], A, True),
    "hangupCall":               (["calls:control"], N, True),
    # AI_OUTBOUND additionally requires calls:create:ai, and that half of the
    # check lives in the handler: one operation carries one scope, and this
    # route serves two kinds of call. The first draft recorded the floor as N,
    # which missed the in-handler decision — createAICall asked for SUPERVISOR
    # on the baseline, and this script only reads the routing table's guards,
    # so it could not see it. (Owner ruling 2026-08-31, adding the 20th scope.)
    "createCall":               (["calls:create"], N, True),
    "monitorCall":              (["calls:monitor"], S, True),

    # Callbacks: work on a call that has not happened yet. listCallbacks
    # filters nothing by caller, so a supervisor running a campaign reads the
    # same queue and resolves a HIGH lead's callback with ?callId= (design 10
    # section 14, #188); a key needs campaigns:read plus calls:read:own for it.
    "listCallbacks":            (["calls:read:own"], N, True),
    "claimCallback":            (["calls:control"], N, True),
    "releaseCallback":          (["calls:control"], N, True),
    "completeCallback":         (["calls:control"], N, True),

    # History.
    "listMyCDRs":               (["history:read:own"], A, True),
    "getMyDay":                 (["history:read:own"], A, True),
    "getCallTranscript":        (["history:read:own"], N, True),
    "getPostCallTranscription": (["history:read:own"], N, True),
    "listCallRecordings":       (["history:read:own"], N, True),
    "getRecordingAudio":        (["history:read:own"], N, True),
    "getCDR":                   (["history:read:own"], A, True),
    "listCDRs":                 (["history:read:queue"], S, True),
    "exportCDRs":               (["history:read:queue"], S, True),
    "exportCDRRecordings":      (["history:read:queue"], S, True),
    "listCallQueueEvents":      (["history:read:queue"], S, True),
    "getReportOverview":        (["reports:read"], S, True),
    "getReportQueues":          (["reports:read"], S, True),
    "getReportDaily":           (["reports:read"], S, True),

    # Quality review.
    "listCallReviews":          (["quality:review"], S, True),
    "createRecordingReview":    (["quality:review"], S, False),  # P8: a human judgement is attributed to a human
    "requestPostCallTranscription": (["quality:review"], S, True),

    # Contacts.
    "listContacts":             (["contacts:read"], N, True),
    "createContact":            (["contacts:write"], N, True),
    "updateContact":            (["contacts:write"], N, True),
    "deleteContact":            (["contacts:write"], N, True),

    # Configuration: reading.
    "listQueues":               (["config:read"], S, True),
    "listQueueAgents":          (["config:read"], S, True),
    "listExtensions":           (["config:read"], D, True),
    "listDIDs":                 (["config:read"], D, True),
    "listFlows":                (["config:read"], D, True),
    "getFlow":                  (["config:read"], D, True),
    "getFlowRevision":          (["config:read"], D, True),
    "listUsers":                (["config:read"], D, True),
    "getSystemHealth":          (["config:read"], D, True),
    "listWebhookSubscriptions": (["config:read"], D, True),
    "getWebhookSubscription":   (["config:read"], D, True),
    "listWebhookDeliveries":    (["config:read"], D, True),

    # Configuration: writing.
    "createExtension":          (["config:write"], D, True),
    "updateExtension":          (["config:write"], D, True),
    "deleteExtension":          (["config:write"], D, True),
    "revealExtensionPassword":  (["config:write"], D, True),
    "createQueue":              (["config:write"], D, True),
    "updateQueue":              (["config:write"], D, True),
    "deleteQueue":              (["config:write"], D, True),
    "reloadQueues":             (["queues:reload"], D, True),
    "staffQueue":               (["config:write"], D, True),
    "unstaffQueue":             (["config:write"], D, True),
    "createDID":                (["config:write"], D, True),
    "updateDID":                (["config:write"], D, True),
    "deleteDID":                (["config:write"], D, True),
    "createFlow":               (["config:write"], D, True),
    "updateFlowDraft":          (["config:write"], D, True),
    "publishFlow":              (["config:write"], D, True),
    "createAgent":              (["config:write"], D, True),
    "updateAgent":              (["config:write"], D, True),
    "deleteAgent":              (["config:write"], D, True),
    "createWebhookSubscription":(["config:write"], D, True),   # P5 lifted
    "updateWebhookSubscription":(["config:write"], D, True),
    "deleteWebhookSubscription":(["config:write"], D, True),

    # Do-not-call list: a compliance control, supervisors and above.
    "listDncNumbers":           (["dnc:read"], S, True),
    "createDncNumber":          (["dnc:write"], S, True),
    "deleteDncNumber":          (["dnc:write"], S, True),

    # Test numbers: exempt from the cross-campaign frequency window and the
    # daily dial cap, protections that exist for customers, so the same floor
    # as the do-not-call list.
    "listTestNumbers":          (["testnumbers:read"], S, True),
    "createTestNumber":         (["testnumbers:write"], S, True),
    "deleteTestNumber":         (["testnumbers:write"], S, True),

    # Campaigns: AI outbound lists that place calls to customers, supervisors
    # and above.
    "listCampaigns":            (["campaigns:read"], S, True),
    "getCampaign":              (["campaigns:read"], S, True),
    "getCampaignSettings":      (["campaigns:read"], S, True),
    "listCampaignContacts":     (["campaigns:read"], S, True),
    "listCampaignAttempts":     (["campaigns:read"], S, True),
    "getCampaignOutcomeSummary":(["campaigns:read"], S, True),
    "createCampaign":           (["campaigns:write"], S, True),
    "updateCampaign":           (["campaigns:write"], S, True),
    "deleteCampaign":           (["campaigns:write"], S, True),
    "startCampaign":            (["campaigns:write"], S, True),
    "pauseCampaign":            (["campaigns:write"], S, True),
    "resumeCampaign":           (["campaigns:write"], S, True),
    "cancelCampaign":           (["campaigns:write"], S, True),
    "importCampaignContacts":   (["campaigns:write"], S, True),

    # Accounts.
    "createUser":               (["users:write"], D, True),
    "updateUser":               (["users:write"], D, True),
    "resetUserPassword":        (["users:write"], D, True),

    # Audit.
    "listAuditLogs":            (["audit:read"], D, True),

    # New: the contract serves itself.
    "getOpenAPI":               ([], ANON, False),

    # New: key management.
    "listAPIKeys":              (["keys:manage"], D, True),
    "createAPIKey":             (["keys:manage"], D, True),
    "getAPIKey":                (["keys:manage"], D, True),
    "updateAPIKey":             (["keys:manage"], D, True),
    "revokeAPIKey":             (["keys:manage"], D, True),
}

# Authorization decisions made inside a handler, in the same shape as OPS.
#
# One operation carries one scope, but some routes serve two things with two
# different answers. Those decisions are not on the routing table, so this
# script's self-check *cannot see them* — which is how the SUPERVISOR check in
# createAICall was missed on 2026-08-31, nearly handing every agent the ability
# to launch outbound bot campaigns. They are listed here so the derivation
# includes them, and so that the next person adding one of these asks first
# whether it needs a line here too.
#
# The key is written "operationId(condition)" because it is not an operation:
# the script counts these separately when it prints cardinalities.
HANDLER_CHECKS = {
    "createCall(kind=AI_OUTBOUND)": (["calls:create", "calls:create:ai"], S, True),
    # The whole floor instead of the queues a subject staffs. The operations
    # name the :queue range; what a holder of the :all one gets is decided in
    # the handlers, the event stream and the ledger's filter
    # (internal/httpapi/supervision.go).
    "listCalls(the whole floor)": (["calls:read:queue", "calls:read:all"], D, True),
    "listCDRs(the whole floor)":  (["history:read:queue", "history:read:all"], D, True),
}

# Narrowings of range, ruled deliberately: a role still reaches the operation
# and sees less through it. narrowings() below compares what a role can reach,
# so it cannot see these, and they are stated here instead:
# (role, the range it held, the range it holds now, date, why).
RANGE_NARROWINGS = [
    ("SUPERVISOR", "calls:read:all", "calls:read:queue", "2026-12-19",
     "owner ruling on #979: a supervisor covers the queues their own agent staffs and the agents "
     "staffing them: live calls, roster, event stream, monitor and forced sign-out"),
    ("SUPERVISOR", "history:read:all", "history:read:queue", "2026-12-19",
     "owner ruling on #979: the same set, for CDRs, exports, queue events, recordings, "
     "transcripts and quality reviews"),
]

RANK = {ANON: 0, N: 1, A: 1, S: 2, D: 3}


def all_checks():
    """OPS and HANDLER_CHECKS together are every authorization decision made."""
    merged = dict(OPS)
    merged.update(HANDLER_CHECKS)
    return merged


def role_scopes():
    """A role's grant is the union of the scopes of every decision it could reach."""
    out = {}
    for role, r in (("AGENT", 1), ("SUPERVISOR", 2), ("ADMIN", 3)):
        s = set()
        for op, (scopes, floor, _) in all_checks().items():
            if floor == ANON:
                continue
            if RANK[floor] <= r:
                s.update(scopes)
        out[role] = sorted(s)
    return out

def widenings():
    """(operation, role) pairs newly reachable. Every one must have been ruled on."""
    g, out = role_scopes(), []
    for op, (sc, floor, _) in sorted(all_checks().items()):
        if floor == ANON or not sc:
            continue
        for role, r in (("AGENT", 1), ("SUPERVISOR", 2), ("ADMIN", 3)):
            if r < RANK[floor] and set(sc) <= set(g[role]):
                out.append((op, floor, role, sc))
    return out


def narrowings():
    """Pairs that stop being reachable. Must be empty: that is a regression, not a design."""
    g, out = role_scopes(), []
    for op, (sc, floor, _) in sorted(all_checks().items()):
        if floor == ANON:
            continue
        for role, r in (("AGENT", 1), ("SUPERVISOR", 2), ("ADMIN", 3)):
            if r >= RANK[floor] and not set(sc) <= set(g[role]):
                out.append((op, floor, role))
    return out


def unapplied_range_narrowings():
    """The ruled ranges a role's grant does not show: the old range is still
    held, or the new one is not."""
    g = role_scopes()
    return [(role, old, new) for role, old, new, _, _ in RANGE_NARROWINGS
            if old in g[role] or new not in g[role]]


def contract_ops():
    """Every operation the contract declares, read as the generated
    enforcement reads it (scripts/gen-opsecurity.mjs, OperationSecurity).

    `security` is an OR of alternatives, and a request is judged by the one
    alternative its credential opens, so each credential's scopes are kept
    apart: "cookie" and "bearer" are the scopes of the cookieSession and the
    apiKeyBearer alternative, None where the operation has no such
    alternative. A union over the alternatives would let a session
    alternative that lost its scope pass behind the key's. csrfHeader rides
    the cookie alternative and carries no scope; a scope on it, or on any
    scheme but the credential's own, is a requirement nothing enforces, and is
    listed in "problems" with every other shape enforcement does not read."""
    spec = json.loads(CONTRACT.read_text(encoding="utf-8"))
    out = {}
    for path, item in spec["paths"].items():
        for method in METHODS:
            op = item.get(method)
            if op is None:
                continue
            where = f"{method.upper()} {path}"
            sec = op.get("security")
            rec = {"where": where, "anonymous": sec == [], "cookie": None,
                   "bearer": None, "problems": []}
            if "operationId" not in op:
                rec["problems"].append("has no operationId")
            if sec is None:
                rec["problems"].append("declares no security")
                sec = []
            for alt in sec:
                if "cookieSession" in alt:
                    kind, scheme = "cookie", "cookieSession"
                elif "apiKeyBearer" in alt:
                    kind, scheme = "bearer", "apiKeyBearer"
                else:
                    rec["problems"].append(f"has an alternative naming only {sorted(alt)}")
                    continue
                if rec[kind] is not None:
                    rec["problems"].append(f"has two {scheme} alternatives")
                rec[kind] = sorted(alt[scheme])
                for name, scopes in alt.items():
                    if name != scheme and scopes:
                        rec["problems"].append(
                            f"puts scopes {scopes} on {name}, which enforcement never checks")
            out[op.get("operationId", where)] = rec
    return out


def contract_drift():
    """Every way OPS and the contract disagree. An operation added to the
    contract without a line here is an operation no role was ever derived
    for; the other direction is a map recording a route that does not exist.

    Each credential's alternative is held to OPS on its own: every operation
    that is not anonymous has a cookieSession alternative carrying exactly
    the OPS scopes, and an apiKeyBearer alternative carrying exactly them
    when OPS records bearer=True, none when it records False."""
    contract, drift = contract_ops(), []
    for op in sorted(set(contract) - set(OPS)):
        drift.append(f"{op} is in the contract but not in OPS")
    for op in sorted(set(OPS) - set(contract)):
        drift.append(f"{op} is in OPS but not in the contract")
    for op in sorted(contract):
        for problem in contract[op]["problems"]:
            drift.append(f"{op} ({contract[op]['where']}) {problem}")
    for op in sorted(set(contract) & set(OPS)):
        scopes, floor, bearer = OPS[op]
        c = contract[op]
        if (floor == ANON) != c["anonymous"]:
            drift.append(f"{op}: OPS records floor={floor} but the contract "
                         f"{'is' if c['anonymous'] else 'is not'} anonymous")
            continue
        want = sorted(scopes)
        for scheme, key, expected in (("cookieSession", "cookie", floor != ANON),
                                      ("apiKeyBearer", "bearer", bearer)):
            have = c[key]
            if expected and have is None:
                drift.append(f"{op}: OPS records an alternative for {scheme} and the contract has none")
            elif not expected and have is not None:
                drift.append(f"{op}: the contract has an alternative for {scheme} {have} "
                             f"that OPS does not record")
            elif have is not None and have != want:
                drift.append(f"{op}: OPS scopes {want} != the contract's {scheme} alternative's {have}")
    return drift


def fail(message):
    """Ends the self-check with a non-zero exit. The gate never rests on
    assert, which python3 -O (or PYTHONOPTIMIZE) strips."""
    sys.exit(f"scopemap.py: {message}")


if __name__ == "__main__":
    unknown = set(s for sc, _, _ in all_checks().values() for s in sc) - set(VOCAB)
    if unknown:
        fail(f"scopes outside the vocabulary: {unknown}")
    print(f"{len(VOCAB)} scopes, {len(OPS)} operations, "
          f"{len(HANDLER_CHECKS)} in-handler decisions\n")
    for role, sc in role_scopes().items():
        print(f"{role} ({len(sc)}): {' '.join(sc)}")

    print("\nWidenings (ruled on: all of them, and only config:read — baseline ruling 8, revision 2):")
    for op, floor, role, sc in widenings():
        print(f"  {op:26} floor={floor:10} {role} holds {sc}")
    if not all(sc == ["config:read"] for *_, sc in widenings()):
        fail("a widening nobody ruled on")

    print(f"\nNarrowings: {narrowings() or 'none'}")
    if narrowings():
        fail("a role lost something it could reach before")

    print("\nNarrowed ranges (ruled on: the operation is still reached, and shows less):")
    for role, old, new, date, why in RANGE_NARROWINGS:
        print(f"  {role}: {old} -> {new} ({date}, {why})")
    if unapplied_range_narrowings():
        fail(f"a ruled range is not what the role holds: {unapplied_range_narrowings()}")

    drift = contract_drift()
    if drift:
        fail("the scope map and the contract differ:\n  " + "\n  ".join(drift))
    print("\nSelf-check passed.")
