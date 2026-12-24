-- barq-edge: تمرير الطلب للمحرك وتطبيق رده فقط. لا قرار كاش هنا (ADR-001).
-- access_by_lua_block  → M.access()
-- header_filter_by_lua → M.header_filter()
-- body_filter_by_lua   → M.body_filter()
-- content_by_lua (@barq_stale_error) → M.stale_error()
--
-- الحالة في متغيرات nginx ($barq_key, $barq_token, $barq_cache) لا في ngx.ctx:
-- ngx.ctx يُمحى عند ngx.exec/error_page، والمتغيرات تبقى.
local cjson = require "cjson.safe"
local store = require "barq_store"

local M = {}

local KILL_SWITCH = "/etc/barq/disabled"
local MAX_BODY = 5 * 1024 * 1024 -- = store.max_body_mb؛ ما يزيد لا يُجمَع أصلًا

-- هيدرات الطلب التي يحتاجها المحرك لبناء المفتاح والقرار (docs/api.md). Host الخام لا يدخل المفتاح
-- (المحرك يبنيه من host = server_name)، لكنه يُحفظ ليعيده التجديد الخلفي كما وصل.
-- Authorization يُمرَّر كي تستطيع قاعدة match.header تجاوز الطلبات المُصرَّح بها (لا تُخدم من
-- كاش مشترك). المحرك لا يخزّنه أبدًا (droppedHeaders في engine/internal/api/edge.go).
local FORWARD = { "Cookie", "Accept-Encoding", "User-Agent", "Sec-CH-UA-Mobile", "Accept-Language", "If-None-Match", "Range", "Authorization", "Host", "X-Forwarded-Proto" }

-- هيدرات رد المحرك الداخلية التي لا تصل للزائر
local INTERNAL = {
    ["x-barq-key"] = true, ["x-barq-lock-token"] = true, ["x-barq-status"] = true,
    ["x-barq-reason"] = true, ["x-barq-fallback"] = true, ["content-length"] = true,
    ["connection"] = true, ["transfer-encoding"] = true,
}

-- هيدرات يرسلها المصدر للمحرك وتُحذف قبل الزائر (SPEC §6.3)
local ORIGIN_HINTS = { "X-Barq-Tags", "X-Barq-TTL", "X-Barq-Stale", "X-Barq-Bypass", "X-Barq-Vary" }

-- فحص الـ kill switch مرة كل ثانية لكل worker بدل stat مع كل طلب
local disabled, disabled_checked = false, 0
local function kill_switch_on()
    local now = ngx.now()
    if now - disabled_checked >= 1 then
        disabled_checked = now
        local f = io.open(KILL_SWITCH, "r")
        disabled = f ~= nil
        if f then f:close() end
    end
    return disabled
end

-- header_value يدمج أسطر الهيدر المكررة. Cookie بـ "; " لا ", ": المحرك يقسم الكوكيز على ";"
-- فدمجها بفاصلة كان يبتلع كوكي الدخول في السطر الثاني داخل قيمة الأول فيُكيَّش طلب مسجَّل.
local function header_value(name, v)
    if type(v) == "table" then
        return table.concat(v, name == "Cookie" and "; " or ", ")
    end
    return v
end

-- apply يطبق رد المحرك (HIT/STALE/STALE-ERROR) على الزائر وينهي الطلب.
local function apply(res)
    for k, v in pairs(res.header) do
        if not INTERNAL[k:lower()] then
            ngx.header[k] = v
        end
    end
    ngx.var.barq_cache = res.header["X-Barq-Cache"] or "HIT"
    local status = tonumber(res.header["X-Barq-Status"]) or 200
    ngx.status = status
    if status == 304 then
        -- لا ngx.exit(304): مسار الردود الخاصة في nginx يحذف ETag من رد 304
        ngx.send_headers()
        return ngx.exit(ngx.HTTP_OK)
    end
    ngx.print(res.body)
    return ngx.exit(ngx.HTTP_OK)
end

-- release يحرر رمز الـ MISS بلا تخزين كي لا ينتظر المتزاحمون مهلة القفل كاملة.
local function release(key, token, status)
    if not token or token == "" then
        return
    end
    local ok, err = ngx.timer.at(0, store.send, { key = key, token = token, status = status, release = true })
    if not ok then
        ngx.log(ngx.ERR, "barq: cannot schedule release: ", err)
    end
end

function M.access()
    local var = ngx.var
    var.barq_cache = "BYPASS"
    if kill_switch_on() then
        return
    end

    local req_headers, herr = ngx.req.get_headers()
    -- أكثر من 100 هيدر: الجدول مبتور وقد يسقط منه Cookie أو Authorization ⇒ لا كاش
    if herr == "truncated" then
        return
    end

    -- طلب تجديد خلفي من المحرك على الـ socket الداخلي: MISS برمزه، بلا lookup
    if var.barq_internal == "1" then
        local key, token = req_headers["X-Barq-Revalidate-Key"], req_headers["X-Barq-Revalidate-Token"]
        if key and token then
            var.barq_key, var.barq_token, var.barq_cache = key, token, "MISS"
            return
        end
    end

    local path, query = var.request_uri:match("^([^?]*)%??(.*)$")
    local headers = {}
    for _, name in ipairs(FORWARD) do
        local v = req_headers[name]
        if v then
            headers[name] = header_value(name, v)
        end
    end
    -- السكيم يدخل مفتاح زيارات http (ADR-011). هيدر وسيط أمامنا (TLS ينتهي عنده) يبقى كما وصل.
    if not headers["X-Forwarded-Proto"] then
        headers["X-Forwarded-Proto"] = var.scheme
    end

    local body = cjson.encode({
        -- server_name لا Host الخام: منع تسميم الكاش عبر Host (SPEC §12)
        host = var.server_name,
        method = ngx.req.get_method(),
        path = path, -- خام كما وصل (بلا فك ترميز) كي لا يتصادم %2F مع /
        query = query,
        headers = headers,
    })

    local res = ngx.location.capture("/_barq_engine/lookup", { method = ngx.HTTP_POST, body = body })

    if res.status == 200 then -- HIT أو STALE
        return apply(res)
    end

    if res.status == 404 then -- MISS
        var.barq_cache = "MISS"
        var.barq_key = res.header["X-Barq-Key"] or ""
        var.barq_token = res.header["X-Barq-Lock-Token"] or "" -- غائب لـ HEAD وللمنتظر الذي انتهت مهلته
        if res.header["X-Barq-Fallback"] == "1" then
            -- نسخة احتياطية موجودة: مسار يحوّل 5xx المصدر إلى STALE-ERROR
            return ngx.exec("@barq_origin_fallback")
        end
        return
    end

    if res.status ~= 204 then
        -- المحرك معطل أو بطيء: fail-open إلى المصدر مباشرة (SPEC §13)
        ngx.log(ngx.WARN, "barq: engine lookup failed with status ", res.status, "; passing through")
    end
end

function M.header_filter()
    local var, resp = ngx.var, ngx.header
    local token = var.barq_token

    if token ~= "" then
        -- الرمز يُستهلك هنا مرة واحدة: إما تجميع للتخزين أو تحرير فوري
        var.barq_token = ""
        local status = ngx.status
        -- فحص مبدئي رخيص؛ القرار النهائي للمحرك
        if (status == 200 or status == 301 or status == 404) and not resp["Set-Cookie"] then
            local hints = {}
            for _, name in ipairs(ORIGIN_HINTS) do
                hints[name] = resp[name]
            end
            ngx.ctx.barq_capture = {
                key = var.barq_key, token = token, status = status,
                headers = ngx.resp.get_headers(), hints = hints, chunks = {}, size = 0,
            }
        else
            release(var.barq_key, token, status)
        end
    end

    for _, name in ipairs(ORIGIN_HINTS) do
        resp[name] = nil
    end
    if var.barq_cache ~= "" then
        resp["X-Barq-Cache"] = var.barq_cache
    end
end

function M.body_filter()
    local ctx = ngx.ctx
    local cap = ctx.barq_capture
    if not cap then
        return
    end

    local chunk, eof = ngx.arg[1], ngx.arg[2]
    if chunk and #chunk > 0 then
        cap.size = cap.size + #chunk
        if cap.size > MAX_BODY then
            ctx.barq_capture = nil
            release(cap.key, cap.token, cap.status)
            return
        end
        cap.chunks[#cap.chunks + 1] = chunk
    end

    if eof then
        ctx.barq_capture = nil
        local ok, err = ngx.timer.at(0, store.send, {
            key = cap.key,
            token = cap.token,
            status = cap.status,
            headers = cap.headers,
            hints = cap.hints,
            body = table.concat(cap.chunks),
        })
        if not ok then
            ngx.log(ngx.ERR, "barq: cannot schedule store: ", err)
        end
    end
end

-- log يحرر قفل MISS لم يُحرَّر: الزائر انقطع (499) أو انقطع المصدر قبل نهاية الجسم فلم يصل
-- body_filter إلى eof، أو انتهى الطلب قبل header_filter أصلًا. بدونه يبقى القفل حتى lock_ttl
-- وينتظره كل زائر لاحق للمفتاح. الجسم الناقص لا يُخزَّن.
function M.log()
    local cap = ngx.ctx.barq_capture
    if cap then
        ngx.ctx.barq_capture = nil
        release(cap.key, cap.token, 0)
        return
    end
    local var = ngx.var
    local token = var.barq_token
    if token and token ~= "" then
        var.barq_token = ""
        release(var.barq_key, token, 0)
    end
end

-- stale_error: المصدر فشل (5xx/timeout) في مسار @barq_origin_fallback → آخر نسخة من المحرك.
-- المحرك يحرر رمز الـ MISS بنفسه عند طلب الـ fallback ($barq_token يُرسل في الهيدر).
function M.stale_error()
    local var = ngx.var
    local res = ngx.location.capture("/_barq_engine/fallback", {
        method = ngx.HTTP_POST,
        vars = { barq_fb_key = var.barq_key, barq_fb_token = var.barq_token },
    })
    var.barq_token = ""
    if res.status == 200 then
        return apply(res)
    end
    -- لا نسخة احتياطية: نعيد خطأ المصدر كما هو
    ngx.header["X-Barq-Cache"] = var.barq_cache
    local upstream = tostring(var.upstream_status or "")
    local code = tonumber(upstream:match("(%d+)%s*$")) or ngx.HTTP_BAD_GATEWAY
    return ngx.exit(code)
end

return M
