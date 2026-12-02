// Package limits reserves shared rate, concurrency and budget capacity in Valkey.
package limits

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/tym83/cozyai/internal/gateway/apierr"
)

// Money converts decimal currency to integer nanounits without floating point.
func Money(s string) (int64, error) {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("invalid decimal")
	}
	r.Mul(r, big.NewRat(1e9, 1))
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, fmt.Errorf("amount outside nanounit range")
	}
	return r.Num().Int64(), nil
}
func Cost(price string, tokens int64) (int64, error) {
	r, ok := new(big.Rat).SetString(price)
	if !ok || r.Sign() < 0 || tokens < 0 {
		return 0, fmt.Errorf("invalid token price")
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Mul(big.NewInt(tokens), big.NewInt(1000))))
	q, rem := new(big.Int), new(big.Int)
	q.QuoRem(r.Num(), r.Denom(), rem)
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("token cost overflow")
	}
	return q.Int64(), nil
}

type Limit struct {
	Entity                string
	RPM, TPM, Concurrency int64
	Budget                int64
	Spent                 int64
	Period                string
}
type reservation struct {
	keys         []string
	limit        Limit
	tokens, cost int64
	local        bool
	minute       int64
}
type Ticket struct {
	entries []reservation
	manager *Manager
	once    sync.Once
}
type counter struct {
	minute                              int64
	rpm, tpm, inflight, spent, reserved int64
	period                              string
	fallbackMinute                      int64
}
type Manager struct {
	Redis    redis.UniversalClient
	Replica  string
	Replicas int
	Now      func() time.Time
	mu       sync.Mutex
	local    map[string]*counter
}

// Each entity is admitted atomically. Cross-entity admission compensates earlier
// reservations on denial; there is never an unreserved admitted request.
var admit = redis.NewScript(`
if redis.call('EXISTS',KEYS[6])==1 then return 0 end
local rpm=tonumber(redis.call('GET',KEYS[1]) or '0')
local tpm=tonumber(redis.call('GET',KEYS[2]) or '0')
local cc=0
for _,v in ipairs(redis.call('HVALS',KEYS[3])) do cc=cc+tonumber(v) end
local reserved=0
for _,v in ipairs(redis.call('HVALS',KEYS[5])) do reserved=reserved+tonumber(v) end
local spent=math.max(tonumber(redis.call('GET',KEYS[4]) or '0'),tonumber(ARGV[8]))
if tonumber(ARGV[1])>0 and rpm+1>tonumber(ARGV[1]) then return 1 end
if tonumber(ARGV[2])>0 and tpm+tonumber(ARGV[4])>tonumber(ARGV[2]) then return 1 end
if tonumber(ARGV[3])>0 and cc+1>tonumber(ARGV[3]) then return 1 end
if tonumber(ARGV[6])>0 and spent+reserved+tonumber(ARGV[5])>tonumber(ARGV[6]) then return 2 end
if tonumber(ARGV[6])>0 and tonumber(redis.call('HGET',KEYS[3],ARGV[7]) or '0')>0 then return 1 end
redis.call('INCR',KEYS[1]);redis.call('EXPIRE',KEYS[1],120)
redis.call('INCRBY',KEYS[2],ARGV[4]);redis.call('EXPIRE',KEYS[2],120)
redis.call('HINCRBY',KEYS[3],ARGV[7],1)
redis.call('SET',KEYS[4],string.format('%.0f',spent));redis.call('EXPIRE',KEYS[4],2764800)
redis.call('HINCRBY',KEYS[5],ARGV[7],ARGV[5])
redis.call('SET',KEYS[6],'1','EX',86400)
return 0`)
var settle = redis.NewScript(`
if redis.call('EXISTS',KEYS[6])==0 then return 0 end
if redis.call('EXISTS',KEYS[2])==1 then redis.call('INCRBY',KEYS[2],ARGV[2]) end
local cc=tonumber(redis.call('HGET',KEYS[3],ARGV[1]) or '0'); if cc>0 then redis.call('HINCRBY',KEYS[3],ARGV[1],-1) end
local reserved=tonumber(redis.call('HGET',KEYS[5],ARGV[1]) or '0'); redis.call('HSET',KEYS[5],ARGV[1],math.max(0,reserved-tonumber(ARGV[3])))
redis.call('INCRBY',KEYS[4],ARGV[4]);redis.call('EXPIRE',KEYS[4],2764800)
if ARGV[5]=='1' and redis.call('EXISTS',KEYS[1])==1 then redis.call('DECR',KEYS[1]) end
redis.call('DEL',KEYS[6]); return 0`)

func (m *Manager) Acquire(ctx context.Context, ls []Limit, tokens, cost int64) (*Ticket, error) {
	t := &Ticket{manager: m}
	for _, l := range ls {
		r, e := m.acquire(ctx, l, tokens, cost)
		if e != nil {
			t.finish(ctx, 0, 0, true)
			return nil, e
		}
		t.entries = append(t.entries, r)
	}
	return t, nil
}
func (m *Manager) acquire(ctx context.Context, l Limit, tokens, cost int64) (reservation, error) {
	minute := m.now().Unix() / 60
	tag := "{" + l.Entity + "}"
	r := reservation{limit: l, tokens: tokens, cost: cost, minute: minute, keys: []string{"cozyai:rl:" + tag + ":rpm:" + strconv.FormatInt(minute, 10), "cozyai:rl:" + tag + ":tpm:" + strconv.FormatInt(minute, 10), "cozyai:cc:" + tag, "cozyai:budget:" + tag + ":" + l.Period, "cozyai:budget:" + tag + ":reserved", "cozyai:reservation:" + tag + ":" + uuid.NewString()}}
	if tokens < 0 || cost < 0 || cost > 1<<52 || l.Budget > 1<<52 || l.Spent > 1<<52 {
		return r, apierr.New(503, apierr.CodeUnavailable, "reservation exceeds exact counter range")
	}
	m.mu.Lock()
	c := m.counter(l.Entity, minute)
	fallback := c.fallbackMinute == minute
	busyBudget := l.Budget > 0 && c.inflight > 0
	m.mu.Unlock()
	if busyBudget {
		return r, denied(1)
	}
	if m.Redis != nil && !fallback {
		_ = m.Redis.Set(ctx, "cozyai:gw:"+m.Replica+":alive", "1", 15*time.Second).Err()
		m.reap(ctx, r.keys)
		n, err := admit.Run(ctx, m.Redis, r.keys, l.RPM, l.TPM, l.Concurrency, tokens, cost, l.Budget, m.Replica, l.Spent).Int()
		if err == nil {
			if n != 0 {
				return r, denied(n)
			}
			m.mu.Lock()
			c := m.counter(l.Entity, minute)
			c.rpm++
			c.tpm += tokens
			c.inflight++
			m.mu.Unlock()
			return r, nil
		}
		// The response may have been lost after Redis applied admission. Compensate
		// that reservation by its id; a duplicate compensation is harmless.
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = settle.Run(cleanup, m.Redis, r.keys, m.Replica, -tokens, cost, 0, 1).Err()
		cancel()
	}
	// Local state is maintained across the outage. Budgeted requests fail closed:
	// an unavailable shared budget cannot be reconstructed safely per replica.
	if l.Budget > 0 {
		return r, apierr.New(503, apierr.CodeUnavailable, "shared budget unavailable")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c = m.counter(l.Entity, minute)
	c.fallbackMinute = minute
	n := int64(max(1, m.Replicas))
	if (l.RPM > 0 && c.rpm+1 > l.RPM/n) || (l.TPM > 0 && c.tpm+tokens > l.TPM/n) || (l.Concurrency > 0 && c.inflight+1 > l.Concurrency/n) {
		return r, denied(1)
	}
	c.rpm++
	c.tpm += tokens
	c.inflight++
	r.local = true
	return r, nil
}
func denied(n int) error {
	if n == 2 {
		return apierr.New(402, apierr.CodeBudgetExceeded, "budget exhausted")
	}
	return apierr.New(429, apierr.CodeRateLimitExceeded, "rate or concurrency limit exceeded").WithRetryAfter(time.Minute)
}
func (t *Ticket) Settle(ctx context.Context, tokens, cost int64) error {
	var err error
	t.once.Do(func() { err = t.finish(ctx, tokens, cost, false) })
	return err
}
func (t *Ticket) finish(ctx context.Context, tokens, cost int64, rollback bool) error {
	var result error
	for _, r := range t.entries {
		m := t.manager
		m.mu.Lock()
		c := m.counter(r.limit.Entity, m.now().Unix()/60)
		c.inflight = max(0, c.inflight-1)
		if c.minute == r.minute {
			c.tpm += tokens - r.tokens
			if rollback {
				c.rpm--
			}
		}
		m.mu.Unlock()
		if r.local {
			continue
		}
		rb := 0
		if rollback {
			rb = 1
		}
		if err := settle.Run(ctx, t.manager.Redis, r.keys, t.manager.Replica, tokens-r.tokens, r.cost, cost, rb).Err(); err != nil {
			result = err
		}
	}
	return result
}
func (m *Manager) Draining(ctx context.Context, id string) (bool, error) {
	if m.Redis == nil {
		return false, nil
	}
	n, err := m.Redis.Exists(ctx, "cozyai:ep:{e:"+id+"}:draining").Result()
	if err != nil {
		return false, nil
	}
	return n > 0, nil
}

var start = redis.NewScript(`if redis.call('EXISTS',KEYS[1])==1 then return 0 end redis.call('HINCRBY',KEYS[2],ARGV[1],1);redis.call('SET',KEYS[3],ARGV[2]);return 1`)

func (m *Manager) Start(ctx context.Context, id string) (bool, error) {
	if m.Redis == nil {
		return true, nil
	}
	base := "cozyai:ep:{e:" + id + "}:"
	n, err := start.Run(ctx, m.Redis, []string{base + "draining", base + "inflight", base + "last"}, m.Replica, time.Now().UnixMilli()).Int()
	if err != nil {
		return true, nil
	}
	return n == 1, nil
}
func (m *Manager) End(ctx context.Context, id string) {
	if m.Redis == nil {
		return
	}
	base := "cozyai:ep:{e:" + id + "}:"
	p := m.Redis.TxPipeline()
	_ = end.Run(ctx, m.Redis, []string{base + "inflight"}, m.Replica).Err()
	p.Set(ctx, base+"last", time.Now().UnixMilli(), 0)
	_, _ = p.Exec(ctx)
}
func (m *Manager) Heartbeat(ctx context.Context) {
	if m.Redis == nil {
		return
	}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		_ = m.Redis.Set(ctx, "cozyai:gw:"+m.Replica+":alive", "1", 15*time.Second).Err()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Manager) counter(entity string, minute int64) *counter {
	if m.local == nil {
		m.local = map[string]*counter{}
	}
	c := m.local[entity]
	if c == nil {
		c = &counter{}
		m.local[entity] = c
	}
	if c.minute != minute {
		c.minute = minute
		c.rpm = 0
		c.tpm = 0
	}
	return c
}

var end = redis.NewScript(`local n=tonumber(redis.call('HGET',KEYS[1],ARGV[1]) or '0');if n>0 then redis.call('HINCRBY',KEYS[1],ARGV[1],-1) end;return 0`)

func (m *Manager) reap(ctx context.Context, keys []string) {
	fields, err := m.Redis.HKeys(ctx, keys[2]).Result()
	if err != nil {
		return
	}
	for _, replica := range fields {
		if replica == m.Replica {
			continue
		}
		n, err := m.Redis.Exists(ctx, "cozyai:gw:"+replica+":alive").Result()
		if err == nil && n == 0 {
			_ = m.Redis.HDel(ctx, keys[2], replica).Err()
			_ = m.Redis.HDel(ctx, keys[4], replica).Err()
		}
	}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}
