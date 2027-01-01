-- SPDX-License-Identifier: Apache-2.0
--
-- Unit test for the call-type preservation aicc_internal relies on before it
-- exports INTERNAL onto a channel (#1217). It runs with a stock interpreter,
-- no switch needed:
--
--   lua freeswitch/tests/aicc_track_test.lua

local script = arg and arg[0] and arg[0]:gsub("tests/[^/]*$", "scripts/aicc_track.lua")
  or "freeswitch/scripts/aicc_track.lua"

local failures = 0
local function check(name, got, want)
  if got ~= want then
    failures = failures + 1
    print(string.format("FAIL %s: got %s, want %s", name, tostring(got), tostring(want)))
  else
    print("ok   " .. name)
  end
end

local function run(vars)
  local set, executed = {}, {}
  _G.argv = { "1002" }
  _G.freeswitch = {
    consoleLog = function() end,
    getGlobalVariable = function() return nil end,
    Dbh = function() error("must not be reached without a DSN") end,
  }
  _G.session = {
    getVariable = function(_, name) if set[name] ~= nil then return set[name] end return vars[name] end,
    setVariable = function(_, name, value) set[name] = value end,
    execute = function(_, app, data)
      executed[#executed + 1] = app .. " " .. tostring(data)
      if app == "export" then
        local name, value = tostring(data):match("^([^=]+)=(.*)$")
        if name ~= nil then set[name] = value end
      end
    end,
  }
  assert(loadfile(script))()
  return set, table.concat(executed, "\n")
end

local set, executed = run({ aicc_call_type = "INTERNAL", direction = "outbound" })
check("an already stamped type is preserved", set.aicc_call_type_before, "INTERNAL")
check("the preserved type is exported to the leg raised", executed, "export aicc_call_type_before=INTERNAL")

set, executed = run({ aicc_call_type_before = "INBOUND", aicc_call_type = "INTERNAL", direction = "outbound" })
check("a preserved type is kept through a later transfer", set.aicc_call_type_before, "INBOUND")
check("the preserved type is exported again", executed,
  "export aicc_call_type_before=INBOUND")

set = run({ direction = "inbound", aicc_extension = "1001" })
check("an inbound leg of a managed phone is INTERNAL", set.aicc_call_type_before, "INTERNAL")

set = run({ direction = "inbound" })
check("an inbound leg without an extension is INBOUND", set.aicc_call_type_before, "INBOUND")

set = run({ direction = "outbound" })
check("an outbound leg without a stamp is OUTBOUND", set.aicc_call_type_before, "OUTBOUND")

set, executed = run({ direction = "outbound", dialed_user = "1002" })
check("an outbound leg with dialed_user exports nothing", set.aicc_call_type_before, nil)
check("an outbound leg with dialed_user executes no export", executed, "")

if failures > 0 then
  print(failures .. " failure(s)")
  os.exit(1)
end
print("all passed")
