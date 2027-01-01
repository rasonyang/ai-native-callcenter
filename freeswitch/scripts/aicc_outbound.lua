-- SPDX-License-Identifier: Apache-2.0
--
-- Outbound recording. Arranges the one stereo file a placement to the trunk is
-- filed under, so a call the application places is recorded exactly like one
-- it receives.
--
-- Neither of the other two paths covers this one. aicc_inbound.lua records the
-- DID that was dialled *in*, and aicc_queue.lua records a caller who reaches a
-- queue — but a placement goes from the agent's channel straight into the
-- trunk dialplan.
--
-- Who decides: the same column as the inbound path, is_recording_enabled on
-- the DID. The DID here is the one the far end will see as the caller id —
-- click-to-dial stamps the deployment's default outbound number onto the
-- agent's leg as effective_caller_id_number, and the trunk dialplan carries it
-- into trunk_clid. A leg that carries no number of its own falls back to
-- $${pstn_gateway_caller_id}, which is a DID row like any other.
--
-- It also stamps that DID as aicc_did and exports it, so the trunk leg carries
-- it (see below, #160), and gives a call dialled on the phone itself the
-- identity click-to-dial stamps on its own (#1041).
--
-- Nothing here may fail the call. This runs between the agent answering and
-- the trunk leg being placed, on a call that is already up: an unreachable
-- database or a DID with no row costs a recording, never a conversation. That
-- is why every failure below logs and returns instead of hanging up, which is
-- the opposite of what aicc_queue.lua does when its queue lookup misses.
--
-- Reached from the deployment's outbound dialplan, which is a deployment's file
-- and not this repository's — this box's is deploy/dev/freeswitch/dialplan/
-- aicc/00_pstn_gateway.xml, and it calls this script before its bridge.

local session = session
if session == nil then return end

local function log(level, message)
  freeswitch.consoleLog(level, "aicc_outbound: " .. message .. "\n")
end

-- The DID the far end sees. trunk_clid is set by the trunk dialplan before it
-- calls this script; effective_caller_id_number is what it was derived from.
local did = session:getVariable("trunk_clid")
if did == nil or did == "" then
  did = session:getVariable("effective_caller_id_number")
end

-- Stamp that DID on the channel and export it, so the trunk leg the dialplan's
-- bridge raises next inherits it (#160): the registry counts the outbound lines
-- a DID has in use from aicc_did on the trunk leg, and a call an agent dialled
-- by hand reaches the trunk through this script and no other path. It runs
-- before the early return below so that a call transferred in while already
-- being recorded is stamped too.
--
-- export_vars is appended to, never replaced: inbound exports four names and
-- the click-to-dial originate exports aicc_call_id, and dropping any of them
-- would orphan the trunk leg from its call. A name already listed is not
-- repeated.
local function with_exported(current, name)
  if current == nil or current == "" then
    return name
  end
  for item in string.gmatch(current, "[^,]+") do
    if item == name then
      return current
    end
  end
  return current .. "," .. name
end

-- One call identity for the file, both legs and the CDR (#1041). Click-to-dial
-- stamps aicc_call_id on the leg it originates; a phone's own INVITE carries
-- none, so it is minted here as aicc_inbound.lua does for a caller, whether or
-- not the call is recorded, and before anything below can return. A leg that
-- has one keeps it.
local call_id = session:getVariable("aicc_call_id")
if call_id == nil or call_id == "" then
  call_id = freeswitch.API():executeString("create_uuid")
  session:setVariable("aicc_call_id", call_id)
  session:setVariable("export_vars", with_exported(session:getVariable("export_vars"), "aicc_call_id"))
  -- The application types a call from the first event that names its id. An
  -- event of the phone's own leg, untyped, reads as INTERNAL. A type already stamped is kept, as in the aicc dialplan's rule
  -- for a platform number.
  local call_type = session:getVariable("aicc_call_type")
  if call_type == nil or call_type == "" then
    session:setVariable("aicc_call_type", "OUTBOUND")
  end
end

if did == nil or did == "" then
  log("debug", "no DID on this call; the trunk leg is not stamped")
else
  session:setVariable("aicc_did", did)
  session:setVariable("export_vars", with_exported(session:getVariable("export_vars"), "aicc_did"))
end

-- The number this call is being dialled at, put on the trunk leg alone. After
-- a transfer to an extension the switch writes the callee's number into the
-- destination and dialed_user of the leg, so the trunk leg has to carry the
-- number the customer was dialled at for a process that finds the call after
-- a restart (#1217). nolocal leaves the placing leg's own aicc_destination
-- stamp (click-to-dial's aicc_destination is what the call was for) untouched;
-- the trunk leg gets this call's actual destination instead of an old stamp.
local destination = session:getVariable("destination_number")
if destination ~= nil and destination ~= "" then
  session:execute("export", "nolocal:aicc_destination=" .. destination)
end

-- The extension that placed this call (click-to-dial or a phone's own INVITE),
-- put on the trunk leg under its own name so the CDR can name the agent's
-- extension as the caller after the placing leg has gone (#1217). Not called
-- aicc_extension: that marks a leg as one of our phones.
local placing_extension = session:getVariable("aicc_extension")
if placing_extension ~= nil and placing_extension ~= "" then
  session:execute("export", "nolocal:aicc_placing_extension=" .. placing_extension)
end

-- A transfer into this path from a call already being recorded keeps that file
-- going: recording_follow_transfer rides the leg, and a second record_session
-- on the same channel would fight it for the same key.
if session:getVariable("aicc_recording_started") == "true" then
  return
end

local enabled = false
local dsn = freeswitch.getGlobalVariable("aicc_lua_dsn")
local dbh = dsn and dsn ~= "" and freeswitch.Dbh(dsn) or nil
if dbh == nil or not dbh:connected() then
  log("warning", "cannot reach the database; placing the call unrecorded")
else
  dbh:query("SELECT is_recording_enabled FROM luacc.dids WHERE number = " ..
    "'" .. tostring(did or ""):gsub("'", "''") .. "'",
    function(row) enabled = row.is_recording_enabled == "t" or row.is_recording_enabled == true end)
  dbh:release()
end

if not enabled then
  return
end

-- UTC, not local time, and this is not a detail.
--
-- The application files the object under recording.Key, which formats the
-- call's start with startedAt.UTC(); the key it looks up is therefore the UTC
-- date. os.date("!%Y/%m/%d") is the same instant in the same zone — the "!"
-- is what makes it UTC. A dialplan's ${strftime(%Y/%m/%d)} would not do: it
-- expands in the switch's local time, and this deployment runs Asia/Shanghai,
-- so every call placed between midnight and 08:00 local would be written under
-- the following day and never found.
local recordings = freeswitch.getGlobalVariable("aicc_recordings_dir") or
  freeswitch.getGlobalVariable("recordings_dir")
if recordings == nil or recordings == "" then
  log("warning", "no recordings directory is configured; placing the call unrecorded")
  return
end

local path = string.format("%s/%s/%s.wav", recordings, os.date("!%Y/%m/%d"), call_id)

-- The recording runs on the trunk leg, from its answer, and not on this one: a
-- transfer moves the customer and ends this leg, and recording_follow_transfer
-- then keeps the one file going with them. Started here it would stop at the
-- transfer, and a queue that records would start the file again over it. So
-- ringing and early media are not in the file, and a call nobody answers has
-- none.
--
-- The swap keeps this leg on the left, where the application expects the agent
-- of a placed call; without it the recorded leg's own audio is on the left.
-- nolocal: puts a variable on the trunk leg alone. aicc_recording_started is on
-- both, so neither leg starts a second recording wherever it goes next.
session:setVariable("aicc_recording_started", "true")
for _, assignment in ipairs({
  "RECORD_STEREO=true",
  "RECORD_STEREO_SWAP=true",
  "recording_follow_transfer=true",
  "aicc_recording_started=true",
  "execute_on_answer=record_session " .. path,
}) do
  session:execute("export", "nolocal:" .. assignment)
end

log("info", string.format("recording %s as %s", tostring(call_id), path))
