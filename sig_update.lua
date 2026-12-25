--[[--
Updater: gets new releases of the plugin from GitHub.

The helper program does the finding, downloading and checking (KOReader's own
HTTPS doesn't verify certificates), in a separate process that reports through
a small file. Then the files are swapped here and KOReader restarts.

@module koplugin.signal.update
]]

local ButtonDialog = require("ui/widget/buttondialog")
local ConfirmBox = require("ui/widget/confirmbox")
local Device = require("device")
local Event = require("ui/event")
local InfoMessage = require("ui/widget/infomessage")
local NetworkMgr = require("ui/network/manager")
local UIManager = require("ui/uimanager")
local ffiutil = require("ffi/util")
local lfs = require("libs/libkoreader-lfs")
local logger = require("logger")
local rapidjson = require("rapidjson")
local util = require("util")
local Client = require("sig_client")
local Core = require("sig_core")
local Format = require("sig_format")
local _ = require("gettext")
local T = ffiutil.template

local Update = {}

local function workDir()
    return Core.plugin_path .. "/.update"
end

local function isRunning(pid)
    local ok = os.execute("kill -0 " .. pid .. " 2>/dev/null")
    return ok == 0 or ok == true
end

local function readStatus()
    local f = io.open(workDir() .. "/status.json", "r")
    if not f then return end
    local text = f:read("*a")
    f:close()
    local st = rapidjson.decode(text)
    return type(st) == "table" and st or nil
end

--- Runs the helper's updater. on_status gets each new report; the last one has
-- the state "ready" or "error". Returns a function that cancels it.
local function run(bin, args, on_status)
    util.makePath(workDir())
    os.remove(workDir() .. "/status.json")
    os.execute("chmod +x " .. util.shell_escape({ bin }) .. " 2>/dev/null")
    local cmd = { bin, "-update-dir", workDir(), "-update-from", Core:version() }
    for _, a in ipairs(args) do table.insert(cmd, a) end
    local p = io.popen(util.shell_escape(cmd) .. " > " .. util.shell_escape({ workDir() .. "/log" }) .. " 2>&1 & echo $!")
    local pid = p and p:read("*l")
    if p then p:close() end
    if not pid or not pid:match("^%d+$") then
        on_status({ state = "error", error = _("The updater didn't start.") })
        return function() end
    end
    local cancelled = false
    local polls = 0
    local function poll()
        if cancelled then return end
        polls = polls + 1
        -- look whether it's running first: it reports just before it ends
        local gone = polls % 4 == 0 and not isRunning(pid)
        local st = readStatus()
        if st and (st.state == "ready" or st.state == "error") then
            return on_status(st)
        elseif gone then
            return on_status({ state = "error", error = _("The updater stopped unexpectedly.") })
        end
        if st then on_status(st) end
        UIManager:scheduleIn(0.5, poll)
    end
    UIManager:scheduleIn(0.5, poll)
    return function()
        cancelled = true
        os.execute("kill " .. pid .. " 2>/dev/null")
    end
end

local function finish(message)
    Update.busy = false
    ffiutil.purgeDir(workDir())
    if message then UIManager:show(InfoMessage:new{ text = message }) end
end

--- Looks for a newer release and offers to install it.
function Update.check(plugin)
    if Update.busy then return end
    local bin, err = Core:helperPath()
    if not bin then
        UIManager:show(InfoMessage:new{ text = err })
        return
    end
    if lfs.attributes(Core.plugin_path .. "/.git") then
        UIManager:show(InfoMessage:new{ text = _("This is a Git checkout of the plugin. Update it with Git.") })
        return
    end
    NetworkMgr:runWhenOnline(function()
        if Update.busy then return end
        Update.busy = true
        local wait = InfoMessage:new{ text = _("Checking for updates…"), dismissable = false }
        UIManager:show(wait)
        run(bin, { "-update", "check" }, function(st)
            if st.state == "working" then return end
            UIManager:close(wait)
            if st.state == "error" then
                finish(T(_("Couldn't check for updates: %1"), st.error or "?"))
            elseif not st.newer then
                finish(T(_("You have the latest version (%1)."), Core:version()))
            else
                finish()
                UIManager:show(ConfirmBox:new{
                    text = T(_("Version %1 is available (%2). You have %3.\n\nInstall it? KOReader restarts when it's done."),
                        st.version, Format.size(st.size), Core:version()),
                    ok_text = _("Install"),
                    ok_callback = function() Update.download(plugin, bin, st) end,
                })
            end
        end)
    end)
end

function Update.download(plugin, bin, release)
    if Update.busy then return end
    Update.busy = true
    local dialog, cancel
    local shown = 0
    local function title(percent)
        return T(_("Downloading version %1… %2%"), release.version, percent)
    end
    dialog = ButtonDialog:new{
        title = title(0),
        title_align = "center",
        dismissable = false,
        buttons = { { { text = _("Cancel"), callback = function()
            cancel()
            UIManager:close(dialog)
            finish()
        end } } },
    }
    UIManager:show(dialog)
    cancel = run(bin, { "-update", "download", "-update-to", release.version }, function(st)
        if st.state == "working" then
            local percent = (st.size or 0) > 0 and math.floor(100 * (st.done or 0) / st.size) or 0
            if percent >= shown + 5 then
                shown = percent
                dialog:setTitle(title(math.min(percent, 100)))
            end
            return
        end
        UIManager:close(dialog)
        if st.state == "error" then
            finish(T(_("Couldn't download the update: %1"), st.error or "?"))
            return
        end
        -- never replace a working helper with none
        local helper = "bin/" .. bin:match("[^/]+$")
        if not util.arrayContains(st.files or {}, helper) then
            finish(_("This release has no helper program for this device."))
            return
        end
        Update.install(plugin, st)
    end)
end

--- Moves the new files into place; puts the old ones back if that fails.
local function swapFiles(files)
    local root, new, old = Core.plugin_path .. "/", workDir() .. "/new/", workDir() .. "/old/"
    local done = {}
    local function move(from, to)
        util.makePath(to:match("^(.*)/"))
        return os.rename(from, to)
    end
    for _, name in ipairs(files) do
        local had = util.fileExists(root .. name)
        local ok, err = true, nil
        if had then ok, err = move(root .. name, old .. name) end
        if ok then
            table.insert(done, { name = name, had = had })
            ok, err = move(new .. name, root .. name)
        end
        if not ok then
            logger.warn("signal: update failed at", name, err)
            for i = #done, 1, -1 do
                local d = done[i]
                if d.had then
                    os.rename(old .. d.name, root .. d.name)
                else
                    os.remove(root .. d.name)
                end
            end
            return nil, err
        end
    end
    os.execute("sync")
    return true
end

function Update.install(plugin, release)
    local wait = InfoMessage:new{ text = _("Installing…"), dismissable = false }
    UIManager:show(wait)
    plugin:closeScreens()
    Core:stopHelper()
    local tries = 0
    local function whenStopped()
        tries = tries + 1
        if not Core:isRemote() and tries < 10 and Client.get("/status", nil, 1) then
            UIManager:scheduleIn(0.5, whenStopped)
            return
        end
        local ok, err = swapFiles(release.files)
        UIManager:close(wait)
        if not ok then
            finish(T(_("Couldn't install the update: %1\n\nThe installed version wasn't changed."), err or "?"))
            return
        end
        logger.info("signal: updated from", Core:version(), "to", release.version)
        Core:set("updated_to", release.version)
        -- the work folder, with the old files, is deleted at the next start
        if Device:canRestart() then
            UIManager:broadcastEvent(Event:new("Restart"))
        else
            UIManager:show(InfoMessage:new{ text = _("The update is installed. Restart KOReader to use it.") })
        end
    end
    UIManager:scheduleIn(0.5, whenStopped)
end

return Update
