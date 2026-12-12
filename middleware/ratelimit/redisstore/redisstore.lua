-- Token-bucket atomic update for celeris ratelimit.
-- KEYS[1]   — rate limit key (full, including user prefix)
-- ARGV[1]   — now (unix nanoseconds, as integer string)
-- ARGV[2]   — refill rate (tokens/sec, as number string)
-- ARGV[3]   — burst (max tokens, integer)
-- ARGV[4]   — ttl (seconds, integer) — expiry for key so unused buckets get collected
-- Returns   — {allowed (0|1), remaining (integer), reset_unix_ns (integer)}
--
-- Bucket state is stored as a hash with fields {tokens, last}. The
-- reset time returned is the unix-ns when a full token will next be
-- available (used by the ratelimit middleware to set Retry-After).

local key   = KEYS[1]
local now   = tonumber(ARGV[1])
local rate  = tonumber(ARGV[2])
local burst = tonumber(ARGV[3])
local ttl   = tonumber(ARGV[4])

local nowStr = ARGV[1]
local state = redis.call('HMGET', key, 'tokens', 'last')
local tokens  = tonumber(state[1])
local lastStr = state[2]
local last    = tonumber(lastStr)
if tokens == nil then
    tokens = burst
    last = now
    lastStr = nowStr
end

-- A caller whose clock is behind the stored last must not move last back:
-- the span since that last would be refilled a second time. Take the later.
-- Unix nanoseconds are above 2^53, so Lua doubles round them: compare and
-- store the decimal strings (same width) to keep last exact.
local behind
if lastStr and #nowStr == #lastStr then
    behind = nowStr < lastStr
else
    behind = now < last
end
if behind then
    now = last
    nowStr = lastStr
end

-- Refill: add (elapsed_seconds * rate) tokens, capped at burst.
local elapsed = (now - last) / 1e9
if elapsed > 0 then
    tokens = math.min(burst, tokens + elapsed * rate)
end

local allowed = 0
if tokens >= 1 then
    allowed = 1
    tokens = tokens - 1
end

redis.call('HMSET', key, 'tokens', tokens, 'last', nowStr)
redis.call('EXPIRE', key, ttl)

local missing = 1 - tokens
if missing < 0 then missing = 0 end
local reset_ns = now + math.ceil(missing * 1e9 / rate)

return {allowed, math.floor(tokens), reset_ns}
