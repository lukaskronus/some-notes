-- hls_png_proxy.lua
-- Automatic local proxy for HLS streams whose segments are wrapped in
-- image containers (PNG/JPEG/GIF/WebP) or base64 text chunks.
-- Place the matching platform binary (hls_png_proxy or hls_png_proxy.exe)
-- in the same directory as this script.

local utils = require 'mp.utils'
local msg   = require 'mp.msg'

local PORT = 12082
local proxy_state = "stopped"   -- stopped | starting | ready

local function urlencode(str)
    if not str then return "" end
    str = str:gsub("\n", "\r\n")
    str = str:gsub("([^%w %-%_%.%~])", function(c)
        return string.format("%%%02X", string.byte(c))
    end)
    return (str:gsub(" ", "+"))
end

local function get_referer()
    local fields = mp.get_property_native("http-header-fields", {})
    if type(fields) == "table" then
        for _, h in ipairs(fields) do
            local v = h:match("^[Rr]eferer:%s*(.+)$")
            if v then return v end
        end
    end
    return ""
end

local function get_proxy_path()
    local dir = mp.get_script_directory()
    if not dir or dir == "" then
        dir = mp.command_native({"expand-path", "~~/scripts/"})
    end
    local platform = mp.get_property_native("platform")
    local name = (platform == "windows") and "hls_png_proxy.exe" or "hls_png_proxy"
    return utils.join_path(dir, name)
end

-- Lightweight readiness probe against the proxy health endpoint.
local function probe_ready()
    local res = mp.command_native({
        name = "subprocess",
        playback_only = false,
        capture_stdout = true,
        capture_stderr = false,
        args = {
            "curl", "-s", "-m", "0.2",
            string.format("http://127.0.0.1:%d/health", PORT)
        },
    })
    if type(res) == "table" and res.status == 0 and res.stdout and res.stdout:find("OK") then
        return true
    end
    return false
end

local function ensure_proxy()
    if proxy_state == "ready" then return true end
    if proxy_state == "starting" then return false end
    proxy_state = "starting"

    local bin = get_proxy_path()
    local f = io.open(bin, "rb")
    if not f then
        msg.error("proxy binary not found: " .. bin)
        proxy_state = "stopped"
        return false
    end
    f:close()

    -- The proxy process is left running after mpv exits. This is intentional:
    -- it is lightweight, avoids startup latency on subsequent launches, and
    -- a second instance simply fails to bind (the existing one continues to
    -- serve). Kill it manually if desired.
    msg.info("starting proxy on :" .. PORT)
    mp.command_native_async({
        name = "subprocess",
        playback_only = false,
        detach = true,          -- fire-and-forget; we do not track the PID
        capture_stdout = false,
        capture_stderr = false,
        args = { bin, tostring(PORT) },
    })

    -- Poll briefly for readiness; fall back to a short timeout so the first
    -- request is not blocked forever if the probe fails for any reason.
    local attempts = 0
    local function try_ready()
        attempts = attempts + 1
        if probe_ready() or attempts >= 8 then
            proxy_state = "ready"
            return
        end
        mp.add_timeout(0.15, try_ready)
    end
    mp.add_timeout(0.1, try_ready)
    return true
end

local function cleanup()
    -- Intentionally do not kill the proxy; see comment in ensure_proxy.
    proxy_state = "stopped"
end
mp.register_event("shutdown", cleanup)

-- Universal interception: any external http(s) URL gets proxied.
-- The server sniffs the payload and picks the right MIME, so we do not
-- need to guess extensions here.
mp.add_hook("on_load", 10, function()
    local url = mp.get_property("stream-open-filename", "")
    if not url or url == "" then return end

    local l = url:lower()
    if not l:find("^https?://") then return end
    if l:find("127%.0%.0%.1") or l:find("localhost") then return end
    if not ensure_proxy() then return end

    -- /m3u8 for playlists; /media for everything else (sniffer + unwrapper).
    local path = l:gsub("%?.*$", "")
    local endpoint = "media"
    if path:find("%.m3u8$") or path:find("%.m3u$") or path:find("playlist") then
        endpoint = "m3u8"
    end

    local ref = get_referer()
    local ua  = mp.get_property("user-agent", "")
    local proxy = string.format(
        "http://127.0.0.1:%d/%s?url=%s&referer=%s&ua=%s",
        PORT, endpoint, urlencode(url), urlencode(ref), urlencode(ua))

    msg.info("proxying " .. endpoint .. ": " .. url)
    mp.set_property("stream-open-filename", proxy)
end)
