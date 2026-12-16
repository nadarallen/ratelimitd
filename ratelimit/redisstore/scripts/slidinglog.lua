-- Atomic sliding-window log rate-limit check matching ARCHITECTURE §4.3 and algo.SlidingLog.
-- KEYS[1]: rate-limit key
-- ARGV: now_us, rate, period_us, burst, cost, nonce

local key = KEYS[1]
local now_us = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local period_us = tonumber(ARGV[3])
local cost = tonumber(ARGV[5])
local nonce = ARGV[6]

local cutoff = now_us - period_us
-- Window is (now_us - period_us, now_us], so prune entries <= cutoff.
redis.call('ZREMRANGEBYSCORE', key, '-inf', string.format('%.0f', cutoff))

local count = redis.call('ZCARD', key)
local allowed = 0
local remaining = 0
local retry_after_us = 0

if count + cost <= rate then
    allowed = 1
    remaining = rate - count - cost
    local now_str = string.format('%.0f', now_us)
    -- Batch ZADD arguments to stay well below Lua 5.1's unpack stack limit for large cost.
    local batch = {}
    local n = 0
    for i = 1, cost do
        n = n + 1
        batch[n] = now_str
        n = n + 1
        batch[n] = now_str .. ':' .. nonce .. ':' .. tostring(i)
        if n >= 1000 then
            redis.call('ZADD', key, unpack(batch))
            batch = {}
            n = 0
        end
    end
    if n > 0 then
        redis.call('ZADD', key, unpack(batch))
    end
else
    allowed = 0
    remaining = rate - count
    local k = count + cost - rate
    local kth = redis.call('ZRANGE', key, k - 1, k - 1, 'WITHSCORES')
    local kth_score = tonumber(kth[2])
    retry_after_us = kth_score + period_us - now_us
end

local reset_after_us = 0
local tail = redis.call('ZRANGE', key, -1, -1, 'WITHSCORES')
if #tail > 0 then
    local newest = tonumber(tail[2])
    reset_after_us = newest + period_us - now_us
end

local ttl_us = period_us
if reset_after_us > ttl_us then
    ttl_us = reset_after_us
end
ttl_us = ttl_us + 1000
local pexpire_ms = math.ceil(ttl_us / 1000) + 1

if #tail > 0 then
    redis.call('PEXPIRE', key, pexpire_ms)
end

return {allowed, remaining, retry_after_us, reset_after_us}
