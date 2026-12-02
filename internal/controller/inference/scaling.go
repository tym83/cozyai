package inference

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// IdleGate persists drain coordination in Valkey, so leader failover does not
// forget the probe interval. Missing counters and errors never permit stopping.
type IdleGate interface {
	ShouldStop(context.Context, string, time.Duration, time.Duration, bool) (bool, error)
}

type ValkeyIdleGate struct{ Client redis.UniversalClient }

// All keys share the endpoint hash tag. Conservatively count every replica's
// in-flight requests, even after heartbeat loss; only the gateway clears them.
const idleScript = `
local nowParts = redis.call('TIME')
local now = tonumber(nowParts[1])*1000 + math.floor(tonumber(nowParts[2])/1000)
if ARGV[3] == '1' then
 redis.call('DEL', KEYS[3])
 return 0
end
local last = tonumber(redis.call('GET', KEYS[1]))
if not last then return 0 end
local counts = redis.call('HVALS', KEYS[2])
for _,value in ipairs(counts) do
 local n = tonumber(value)
 if not n or n ~= 0 then
  redis.call('DEL', KEYS[3])
  return 0
 end
end
if now-last <= tonumber(ARGV[1]) then
 redis.call('DEL', KEYS[3])
 return 0
end
local drain = tonumber(redis.call('GET', KEYS[3]))
if not drain then
 redis.call('SET', KEYS[3], now, 'PX', 300000)
 return 0
end
if now-drain < tonumber(ARGV[2]) then return 0 end
redis.call('PEXPIRE', KEYS[3], 300000)
return 1
`

func (g *ValkeyIdleGate) ShouldStop(ctx context.Context, endpoint string, idle, probe time.Duration, activate bool) (bool, error) {
	if idle <= 0 || probe <= 0 {
		return false, fmt.Errorf("idle and probe intervals must be positive")
	}
	prefix := "cozyai:ep:{e:" + endpoint + "}:"
	active := "0"
	if activate {
		active = "1"
	}
	n, err := g.Client.Eval(ctx, idleScript, []string{prefix + "last", prefix + "inflight", prefix + "draining"}, idle.Milliseconds(), probe.Milliseconds(), active).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// DesiredReplicas uses the same shared counters as the idle gate. It is a
// scale-up signal; replicas are drained separately before scale-to-zero.
func (g *ValkeyIdleGate) DesiredReplicas(ctx context.Context, endpoint string, target, maximum int32) (int32, error) {
	if target < 1 || maximum < 1 {
		return 0, fmt.Errorf("target and maximum replicas must be positive")
	}
	values, err := g.Client.HVals(ctx, "cozyai:ep:{e:"+endpoint+"}:inflight").Result()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, value := range values {
		n, err := strconv.ParseInt(value, 10, 32)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid shared in-flight counter")
		}
		total += n
	}
	replicas := (total + int64(target) - 1) / int64(target)
	return int32(min(replicas, int64(maximum))), nil
}
