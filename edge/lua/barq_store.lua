-- إرسال رد المصدر إلى المحرك بعد انتهاء الرد للزائر (ngx.timer — لا يؤخر أحدًا).
-- cosocket مباشر على الـ socket: لا اعتماد على lua-resty-http غير الموجود في صورة openresty:alpine.
local M = {}

local SOCKET = "unix:/run/barq/engine.sock"
local TIMEOUT_MS = 2000

-- هيدرات تخص اتصال الرد الأصلي ولا معنى لها في طلب store
local SKIP = {
    ["content-length"] = true, ["connection"] = true, ["transfer-encoding"] = true,
    ["keep-alive"] = true, ["x-barq-cache"] = true,
}

local function add_header(lines, name, value)
    if value == nil then
        return
    end
    if type(value) == "table" then
        for _, v in ipairs(value) do
            lines[#lines + 1] = name .. ": " .. v
        end
    else
        lines[#lines + 1] = name .. ": " .. value
    end
end

function M.send(premature, job)
    if premature then
        return
    end

    -- release: تحرير رمز الـ MISS بلا جسم (رد غير قابل للكاش) كي لا ينتظر المتزاحمون المهلة
    local body = job.body or ""
    local lines = {
        "POST /_barq/store HTTP/1.1",
        "Host: barq-engine",
        "Connection: close",
        "X-Barq-Key: " .. job.key,
        "X-Barq-Lock-Token: " .. job.token,
        "X-Barq-Status: " .. job.status,
        "Content-Length: " .. #body,
    }
    if job.release then
        lines[#lines + 1] = "X-Barq-Release: 1"
    end
    for name, value in pairs(job.headers or {}) do
        local lname = name:lower()
        if not SKIP[lname] and lname:sub(1, 7) ~= "x-barq-" then
            add_header(lines, name, value)
        end
    end
    for name, value in pairs(job.hints or {}) do
        add_header(lines, name, value)
    end

    local sock = ngx.socket.tcp()
    sock:settimeouts(TIMEOUT_MS, TIMEOUT_MS, TIMEOUT_MS)
    local ok, err = sock:connect(SOCKET)
    if not ok then
        ngx.log(ngx.WARN, "barq: store connect failed: ", err)
        return
    end

    local _, serr = sock:send({ table.concat(lines, "\r\n"), "\r\n\r\n", body })
    if serr then
        ngx.log(ngx.WARN, "barq: store send failed: ", serr)
        sock:close()
        return
    end

    local status_line, rerr = sock:receive("*l")
    sock:close()
    if not status_line then
        ngx.log(ngx.WARN, "barq: store read failed: ", rerr)
        return
    end
    -- 201 مخزن، 204 حُرِّر، 422 غير قابل للكاش (متوقع)؛ غير ذلك يستحق التسجيل
    local code = tonumber(status_line:match("^HTTP/%d%.%d (%d+)"))
    if code ~= 201 and code ~= 204 and code ~= 422 then
        ngx.log(ngx.WARN, "barq: store rejected: ", status_line)
    end
end

return M
