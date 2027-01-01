-- SPDX-License-Identifier: Apache-2.0
--
-- Unit test for the call identity (#1041), the aicc_did / export_vars stamping
-- and the recording's file name in scripts/aicc_outbound.lua. It runs with a
-- stock interpreter, no switch needed:
--
--   lua freeswitch/tests/aicc_outbound_test.lua
--
-- The script is loaded with a fake `session` and `freeswitch`. The database is
-- unreachable unless a case says what the DID's recording column holds. The real
-- behaviour on a channel is verified on a switch (issues #160 and #1041).

local script = arg and arg[0] and arg[0]:gsub("tests/[^/]*$", "scripts/aicc_outbound.lua")
  or "freeswitch/scripts/aicc_outbound.lua"

local failures = 0
local function check(name, got, want)
  if got ~= want then
    failures = failures + 1
    print(string.format("FAIL %s: got %s, want %s", name, tostring(got), tostring(want)))
  else
    print("ok   " .. name)
  end
end

local MINTED = "01a2a7f3-adf4-7ecc-a196-67df4262fbcc"

-- recording is the DID's is_recording_enabled ("t" or "f"); nil leaves the
-- switch without a DSN, so the database is unreachable.
local function run(vars, recording)
  local set, logs, executed = {}, {}, {}
  local globals = {}
  if recording ~= nil then
    globals = { aicc_lua_dsn = "dsn", aicc_recordings_dir = "/rec" }
  end
  _G.freeswitch = {
    API = function()
      return { executeString = function(_, cmd)
        if cmd == "create_uuid" then return MINTED end
        error("unexpected api command " .. cmd)
      end }
    end,
    consoleLog = function(level, message) logs[#logs + 1] = level .. " " .. message end,
    getGlobalVariable = function(name) return globals[name] end,
    Dbh = function()
      if recording == nil then error("must not be reached without a DSN") end
      return {
        connected = function() return true end,
        query = function(_, _, cb) cb({ is_recording_enabled = recording }) end,
        release = function() end,
      }
    end,
  }
  _G.session = {
    getVariable = function(_, name) if set[name] ~= nil then return set[name] end return vars[name] end,
    setVariable = function(_, name, value) set[name] = value end,
    execute = function(_, app, data) executed[#executed + 1] = app .. " " .. tostring(data) end,
  }
  assert(loadfile(script))()
  return set, logs, executed
end

local set, _, executed = run({ trunk_clid = "95001" })
check("stamps aicc_did from trunk_clid", set.aicc_did, "95001")
check("absent export_vars becomes the two names", set.export_vars, "aicc_call_id,aicc_did")
check("no recording without a database", #executed, 0)

set = run({ effective_caller_id_number = "95002", export_vars = "aicc_call_id" })
check("falls back to effective_caller_id_number", set.aicc_did, "95002")
check("appends to export_vars", set.export_vars, "aicc_call_id,aicc_did")

set = run({ trunk_clid = "95001", export_vars = "aicc_call_id,aicc_did,aicc_language,aicc_call_type" })
check("does not duplicate the name", set.export_vars, "aicc_call_id,aicc_did,aicc_language,aicc_call_type")

set = run({ trunk_clid = "95001", export_vars = "aicc_didx,aicc_call_id" })
check("a name that merely contains it is not a match", set.export_vars, "aicc_didx,aicc_call_id,aicc_did")

set = run({ trunk_clid = "95001", export_vars = "", aicc_recording_started = "true" })
check("stamped before the already-recording early return", set.aicc_did, "95001")
check("exported before the already-recording early return", set.export_vars, "aicc_call_id,aicc_did")

-- The trunk leg gets the number it is being dialled at, alone: the placing
-- leg's own aicc_destination stamp (if any) is left as it was (#1217).
set, _, executed = run({ trunk_clid = "95001", destination_number = "13900139000" })
check("destination_number goes to the trunk leg",
  table.concat(executed, "\n"), "export nolocal:aicc_destination=13900139000")
check("the placing leg gets no aicc_destination of its own", set.aicc_destination, nil)
check("aicc_destination is not appended to export_vars", set.export_vars, "aicc_call_id,aicc_did")

set, _, executed = run({ trunk_clid = "95001", destination_number = "13900139000",
  aicc_destination = "1002" })
check("a trunk leg is given the current destination, not an old stamp",
  table.concat(executed, "\n"), "export nolocal:aicc_destination=13900139000")
check("an existing aicc_destination on the placing leg is left alone", set.aicc_destination, nil)

-- The trunk leg carries the placing phone's extension under its own name so
-- the CDR can name the agent's phone after the placing leg is gone (#1217).
set, _, executed = run({ trunk_clid = "95001", destination_number = "13900139000",
  aicc_extension = "1010" })
check("the placing extension goes to the trunk leg",
  table.concat(executed, "\n"),
  "export nolocal:aicc_destination=13900139000\nexport nolocal:aicc_placing_extension=1010")
check("the placing leg gets no aicc_placing_extension of its own", set.aicc_placing_extension, nil)

local logs
set, logs = run({ aicc_call_id = "known", export_vars = "aicc_call_id" })
check("empty DID sets no aicc_did", set.aicc_did, nil)
check("empty DID leaves export_vars alone", set.export_vars, nil)
check("empty DID logs at debug", logs[1] ~= nil and logs[1]:find("^debug") ~= nil, true)

set = run({ trunk_clid = "", effective_caller_id_number = "", aicc_recording_started = "true" })
check("empty DID on the early-return path sets nothing", set.aicc_did, nil)

-- The call's identity (#1041). A phone's own INVITE has none; it is minted, set
-- and exported beside the names already there on every path the script can take.
local function minted(name, vars, recording, want_exported)
  vars.trunk_clid, vars.uuid = "95001", "chan-1"
  local got, _, ran = run(vars, recording)
  check(name .. ": an id is minted", got.aicc_call_id, MINTED)
  check(name .. ": exported beside the names already there", got.export_vars, want_exported)
  check(name .. ": the call is typed", got.aicc_call_type, "OUTBOUND")
  return ran
end

-- Everything the script executes for a recorded call: the trunk leg, and it
-- alone, records from its answer, follows its transfers, has the agent on the
-- left, and is marked as recorded. Nothing records on the leg the script runs on.
local function recorded(id)
  return table.concat({
    "export nolocal:RECORD_STEREO=true",
    "export nolocal:RECORD_STEREO_SWAP=true",
    "export nolocal:recording_follow_transfer=true",
    "export nolocal:aicc_recording_started=true",
    "export nolocal:execute_on_answer=record_session /rec/" .. os.date("!%Y/%m/%d") .. "/" .. id .. ".wav",
  }, "\n")
end
executed = minted("recording on", { export_vars = "aicc_parent_channel" }, "t",
  "aicc_parent_channel,aicc_call_id,aicc_did")
check("recording on: the trunk leg records under the minted id", table.concat(executed, "\n"), recorded(MINTED))
executed = minted("recording off", {}, "f", "aicc_call_id,aicc_did")
check("recording off: nothing is recorded", #executed, 0)
executed = minted("no database", {}, nil, "aicc_call_id,aicc_did")
check("no database: nothing is recorded", #executed, 0)
executed = minted("already recording", { aicc_recording_started = "true" }, "t", "aicc_call_id,aicc_did")
check("already recording: no second recording", #executed, 0)

set = run({ uuid = "chan-1" })
check("no DID: an id is minted", set.aicc_call_id, MINTED)
check("no DID: exported", set.export_vars, "aicc_call_id")

set, _, executed = run({ trunk_clid = "95001", uuid = "chan-1", aicc_call_id = "known",
  export_vars = "aicc_call_id" }, "t")
check("an id: kept", set.aicc_call_id, nil)
check("an id: not exported twice", set.export_vars, "aicc_call_id,aicc_did")
check("an id: the trunk leg records under it", table.concat(executed, "\n"), recorded("known"))
check("an id: this leg starts no other recording later", set.aicc_recording_started, "true")
-- A caller from the carrier whom a queue forwards out: an INBOUND call, with an
-- id and no type.
check("an id: the call is not typed here", set.aicc_call_type, nil)

set = run({ trunk_clid = "95001", aicc_call_type = "INTERNAL" })
check("no id and a type: the type is kept", set.aicc_call_type, nil)

if failures > 0 then
  print(failures .. " failure(s)")
  os.exit(1)
end
print("all passed")
