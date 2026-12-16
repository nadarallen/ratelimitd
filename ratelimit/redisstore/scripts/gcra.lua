-- Atomic GCRA rate-limit check matching ARCHITECTURE §4.2 and algo.GCRA.
-- KEYS[1]: rate-limit key
-- ARGV: now_us, rate, period_us, burst, cost

local key = KEYS[1]
local now_us = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local period_us = tonumber(ARGV[3])
local burst = tonumber(ARGV[4])
local cost = tonumber(ARGV[5])

local t = math.ceil(period_us / rate)
if t < 1 then
    t = 1
end

local stored = redis.call('GET', key)
local tat = now_us
if stored ~= false then
    local stored_tat = tonumber(stored)
    if stored_tat > tat then
        tat = stored_tat
    end
end

local increment = t * cost
local burst_offset = t * burst
-- Subtract before adding so denied requests never exceed now_us + 2*B*T > 2^53.
local diff = (now_us - tat) + (burst_offset - increment)

local allowed = 0
local out_tat = tat
local remaining = 0
local retry_after_us = 0
local reset_after_us = 0

if diff >= 0 then
    local new_tat = tat + increment
    allowed = 1
    out_tat = new_tat
    remaining = math.floor(diff / t)
    reset_after_us = new_tat - now_us
else
    allowed = 0
    out_tat = tat
    local avail = (now_us - tat) + burst_offset
    if avail < 0 then
        avail = 0
    end
    remaining = math.floor(avail / t)
    retry_after_us = -diff
    reset_after_us = tat - now_us
end

local ttl_us = reset_after_us + 1000
local pexpire_ms = math.ceil(ttl_us / 1000) + 1

redis.call('SET', key, string.format('%.0f', out_tat))
redis.call('PEXPIRE', key, pexpire_ms)

return {allowed, remaining, retry_after_us, reset_after_us}
