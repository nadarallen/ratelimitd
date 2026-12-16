-- Atomic token-bucket rate-limit check matching ARCHITECTURE §4.1 and algo.TokenBucket.
-- KEYS[1]: rate-limit key
-- ARGV: now_us, rate, period_us, burst, cost

local key = KEYS[1]
local now_us = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local period_us = tonumber(ARGV[3])
local burst = tonumber(ARGV[4])
local cost = tonumber(ARGV[5])

local r = rate / period_us

local vals = redis.call('HMGET', key, 'tokens', 'last')
local tokens
local last
if vals[1] == false or vals[2] == false then
    tokens = burst
    last = now_us
else
    tokens = tonumber(vals[1])
    last = tonumber(vals[2])
end

local elapsed = now_us - last
if elapsed < 0 then
    elapsed = 0
end
tokens = tokens + (elapsed * r)
if tokens > burst then
    tokens = burst
end
if now_us > last then
    last = now_us
end

local function ceil_wait_us(cur_tokens, target, rate_per_us)
    if cur_tokens >= target then
        return 0
    end
    local us = math.ceil((target - cur_tokens) / rate_per_us)
    while cur_tokens + (us * rate_per_us) < target do
        us = us + 1
    end
    return us
end

local allowed = 0
local retry_after_us = 0
if tokens >= cost then
    tokens = tokens - cost
    allowed = 1
else
    retry_after_us = ceil_wait_us(tokens, cost, r)
end

local remaining = math.floor(tokens)
local reset_after_us = ceil_wait_us(tokens, burst, r)
local ttl_us = reset_after_us + 1000
local pexpire_ms = math.ceil(ttl_us / 1000) + 1

redis.call('HSET', key, 'tokens', string.format('%.17g', tokens), 'last', string.format('%.0f', last))
redis.call('PEXPIRE', key, pexpire_ms)

return {allowed, remaining, retry_after_us, reset_after_us}
