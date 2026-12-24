-- SPDX-License-Identifier: Apache-2.0
--
-- Queue entry point: puts the caller into a mod_callcenter queue and decides
-- what happens when they come back out without an agent.
--
-- Reached two ways: the bot calls transfer_to_agent and the application
-- transfers the caller here, or aicc_inbound falls back here because the bot
-- could not take the call at all.
--
-- Distribution, music on hold and announcements belong to mod_callcenter. This
-- script owns only the boundary: entry, and the overflow decision on exit.

local session = session
if session == nil then return end

local ext = argv[1] or session:getVariable("destination_number")

local function log(level, message)
  freeswitch.consoleLog(level, "aicc_queue: " .. message .. "\n")
end

local function quote(value)
  return "'" .. tostring(value or ""):gsub("'", "''") .. "'"
end

-- One call identity, for the recording's file, the CDR and a bot this caller
-- overflows to (#1041). A caller from aicc_inbound.lua and a call the
-- application placed carry one; an agent's phone that dials the queue's
-- extension itself does not, so it is minted here as aicc_inbound.lua does.
-- export sets it and appends it to export_vars.
local call_id = session:getVariable("aicc_call_id")
if call_id == nil or call_id == "" then
  call_id = freeswitch.API():executeString("create_uuid")
  session:execute("export", "aicc_call_id=" .. call_id)
  -- Typed as the application types it, so a bot this call overflows to does not
  -- write it up as a customer's. Only one of our phones is: aicc_extension
  -- comes from the directory.
  local extension = session:getVariable("aicc_extension")
  local call_type = session:getVariable("aicc_call_type")
  if extension ~= nil and extension ~= "" and (call_type == nil or call_type == "") then
    session:setVariable("aicc_call_type", "INTERNAL")
  end
end

local dsn = freeswitch.getGlobalVariable("aicc_lua_dsn")
local dbh = dsn and dsn ~= "" and freeswitch.Dbh(dsn) or nil
if dbh == nil or not dbh:connected() then
  log("err", "cannot reach the database")
  session:hangup("TEMPORARY_FAILURE")
  return
end

local queue = nil
dbh:query("SELECT name, is_recording_enabled, overflow_type, overflow_target, overflow_sound " ..
  "FROM luacc.queues WHERE ext_number = " .. quote(ext), function(row) queue = row end)
dbh:release()

if queue == nil then
  log("warning", "no queue serves extension " .. tostring(ext))
  session:hangup("UNALLOCATED_NUMBER")
  return
end

if not session:answered() then
  session:answer()
end

-- The switch's own end to the part of this call an agent serves (#637),
-- counted from the call's first queue entry and never moved after it. The
-- first entry fixes the deadline on the channel (aicc_max_call_duration_agent_at,
-- epoch seconds); a transfer to another queue, a FORWARD overflow, or a bot in
-- between and a queue again, finds it there and keeps it. Every entry deletes
-- the channel's scheduled tasks, so the bot-side kill a bot left goes (the
-- call is not the bot's any more), and schedules the transfer to the extension
-- in dialplan/aicc.xml that marks the leg MAX_CALL_DURATION and hangs it up at
-- that deadline; the agent leg bridged to it ends with it. A wait in the queue
-- counts: a caller nobody answers is ended too.
--
-- The cap is the application's, pushed on every connect; until then, and for a
-- value that is not a positive whole number, the shipped default of 3600 s.
-- Always with the +: without it the number is an absolute time.
local AGENT_CAP_DEFAULT_SEC = 3600

local function seconds_setting(name, default)
  local n = tonumber(freeswitch.getGlobalVariable(name) or "")
  if n == nil or n < 1 or n ~= math.floor(n) then
    return default
  end
  return math.floor(n)
end

local deadline = tonumber(session:getVariable("aicc_max_call_duration_agent_at") or "")
if deadline == nil then
  deadline = os.time() + seconds_setting("aicc_max_call_duration_agent_sec", AGENT_CAP_DEFAULT_SEC)
  session:setVariable("aicc_max_call_duration_agent_at", string.format("%d", deadline))
end
freeswitch.API():executeString("sched_del " .. session:getVariable("uuid"))
session:execute("sched_transfer", string.format("+%d aicc_max_call_duration_agent XML aicc",
  math.max(math.floor(deadline - os.time()), 1)))

-- A caller transferred in from the bot is already being recorded, and
-- recording_follow_transfer keeps that file going. Only a call that reached
-- the queue without a bot leg needs recording started here.
if (queue.is_recording_enabled == "t" or queue.is_recording_enabled == true)
    and session:getVariable("aicc_recording_started") ~= "true" then
  local recordings = freeswitch.getGlobalVariable("aicc_recordings_dir") or
    freeswitch.getGlobalVariable("recordings_dir")
  session:setVariable("RECORD_STEREO", "true")
  session:setVariable("recording_follow_transfer", "true")
  session:setVariable("aicc_recording_started", "true")
  session:execute("record_session",
    string.format("%s/%s/%s.wav", recordings, os.date("!%Y/%m/%d"), call_id))
end

session:setVariable("aicc_queue", queue.name)
session:execute("callcenter", queue.name)

-- Past this point the caller left the queue without being bridged to an agent:
-- they waited too long, no agent was staffed, or the queue rejected them. A
-- caller who was bridged and then hung up is no longer here at all.
if not session:ready() then return end

local cause = session:getVariable("cc_cause") or "unknown"
local cancel_reason = session:getVariable("cc_cancel_reason") or ""
log("info", string.format("queue %s exit cause=%s reason=%s", queue.name, cause, cancel_reason))

local overflow = queue.overflow_type or "ANNOUNCE_HANGUP"

if overflow == "BOT_FLOW" then
  -- Hand the caller back to a bot, typically to take a message. The DID the
  -- bot leg dials selects the flow, exactly as on the inbound path — and the
  -- bot leg needs the same correlation headers as the inbound path, or the
  -- application cannot resolve the flow or transfer this caller again.
  local target = queue.overflow_target
  if target ~= nil and target ~= "" then
    local language = "en"
    local target_dbh = freeswitch.Dbh(dsn)
    if target_dbh:connected() then
      target_dbh:query("SELECT language FROM luacc.dids WHERE number = " .. quote(target),
        function(row) language = row.language end)
      target_dbh:release()
    end

    session:setVariable("sip_h_X-AICC-Call-ID", call_id)
    session:setVariable("sip_h_X-AICC-DID", target)
    session:setVariable("sip_h_X-AICC-Language", language)
    session:setVariable("sip_h_X-AICC-ANI", session:getVariable("caller_id_number") or "")
    -- The type travels as on the inbound path: an agent's own call that
    -- overflowed here is still theirs, and the bot must not write it up as a
    -- customer's call it contained. A customer's channel carries none.
    local call_type = session:getVariable("aicc_call_type")
    if call_type ~= nil and call_type ~= "" then
      session:setVariable("sip_h_X-AICC-Call-Type", call_type)
    end
    session:setVariable("sip_h_X-AICC-Channel-ID", session:getVariable("uuid"))
    session:setVariable("sip_h_X-AICC-Overflow-Queue", queue.name)
    session:execute("bridge",
      "{absolute_codec_string=PCMU,PCMA}sofia/gateway/aicc_bot/" .. target)
    if not session:ready() then return end
  end
  session:hangup("NORMAL_CLEARING")

elseif overflow == "FORWARD" then
  local target = queue.overflow_target
  if target ~= nil and target ~= "" then
    session:execute("transfer", target .. " XML aicc")
    return
  end
  session:hangup("NORMAL_CLEARING")

else -- ANNOUNCE_HANGUP
  local sound = queue.overflow_sound
  if sound ~= nil and sound ~= "" then
    session:execute("playback", sound)
  end
  session:hangup("NORMAL_CLEARING")
end
