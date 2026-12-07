package classic

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/redis"
	"go.laravel.com/session"
)

// Laravel Classic's Redis stores. Every key starts with Laravel Classic's
// Redis prefix (REDIS_PREFIX, by default Str::slug(APP_NAME).'-database-'),
// and the stores use the connections Laravel Classic's config/cache.php,
// session.php and queue.php name by default.

// env reads a variable from the process environment, where Laravel for Go
// exports its .env, treating Laravel Classic's "null" as unset.
func env(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok && v != "" && v != "null" {
		return v
	}
	return fallback
}

func redisPrefix(ctx context.Context) string {
	return env("REDIS_PREFIX", slug(config.From(ctx).App.Name)+"-database-")
}

// ConfigureRedis points Laravel for Go's default and cache Redis connections
// at the server Laravel Classic's REDIS_HOST, REDIS_PORT, REDIS_USERNAME,
// REDIS_PASSWORD and REDIS_SCHEME describe, as Laravel Cloud sets them, when
// REDIS_URL isn't set. Call it from Options.Configure.
func ConfigureRedis(cfg *config.Config) {
	if env("REDIS_URL", "") != "" || env("REDIS_HOST", "") == "" {
		return
	}
	u := url.URL{Scheme: "redis", Host: env("REDIS_HOST", "") + ":" + env("REDIS_PORT", "6379")}
	if env("REDIS_SCHEME", "") == "tls" {
		u.Scheme = "rediss"
	}
	if password := env("REDIS_PASSWORD", ""); password != "" {
		u.User = url.UserPassword(env("REDIS_USERNAME", ""), password)
	}
	for name, conn := range cfg.Redis.Connections {
		conn.URL = u.String()
		cfg.Redis.Connections[name] = conn
	}
}

// RedisSessionStore keeps sessions where Laravel Classic's redis session
// driver does: as cache entries on the session connection (SESSION_CONNECTION,
// or default), keyed by the cache prefix and the session ID, holding the
// serialized JSON of the session's attributes.
type RedisSessionStore struct{}

func (RedisSessionStore) key(ctx context.Context, id string) (redis.Client, string) {
	return redis.Connection(ctx, env("SESSION_CONNECTION", "default")), redisPrefix(ctx) + config.From(ctx).Cache.Prefix + id
}

func (s RedisSessionStore) Read(ctx context.Context, id string) ([]byte, error) {
	client, key := s.key(ctx, id)
	value, err := client.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := unserialize(value)
	if err != nil {
		return nil, err
	}
	raw, ok := data.(string)
	if !ok {
		return nil, fmt.Errorf("classic: session %s isn't a serialized string", id)
	}
	return payloadToGo(ctx, []byte(raw))
}

func (s RedisSessionStore) Write(ctx context.Context, id string, encoded []byte, _ session.Write) error {
	raw, err := payloadToClassic(ctx, encoded)
	if err != nil {
		return err
	}
	var b strings.Builder
	serializeString(&b, string(raw))
	client, key := s.key(ctx, id)
	return client.Set(ctx, key, b.String(), config.From(ctx).Session.Lifetime).Err()
}

func (s RedisSessionStore) Destroy(ctx context.Context, id string) error {
	client, key := s.key(ctx, id)
	return client.Del(ctx, key).Err()
}

// RedisCacheStore reads and writes Laravel Classic's redis cache store:
// values on the cache connection (REDIS_CACHE_CONNECTION, cache) and locks
// on the lock connection (REDIS_CACHE_LOCK_CONNECTION, default). Like
// Laravel Classic's RedisStore, it stores numbers as they are, so INCRBY
// works on them, and serializes everything else.
type RedisCacheStore struct{}

func (RedisCacheStore) values(ctx context.Context) redis.Client {
	return redis.Connection(ctx, config.From(ctx).Cache.RedisConnection)
}

func (RedisCacheStore) locks(ctx context.Context) redis.Client {
	return redis.Connection(ctx, config.From(ctx).Cache.RedisLockConnection)
}

// numeric matches the strings PHP's is_numeric accepts, which RedisStore
// stores unserialized.
var numeric = regexp.MustCompile(`^\s*[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?\s*$`)

func redisEncode(value []byte) (string, error) {
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return "", err
	}
	switch v := v.(type) {
	case float64:
		return strings.TrimSpace(string(value)), nil
	case string:
		if numeric.MatchString(v) {
			return v, nil
		}
	}
	return serializeJSON(value)
}

// redisDecode reads a value RedisStore stored. A bare number reads as a
// JSON number, even when PHP stored a numeric string.
func redisDecode(value string) ([]byte, error) {
	if numeric.MatchString(value) {
		trimmed := strings.TrimSpace(value)
		if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return strconv.AppendInt(nil, n, 10), nil
		}
		f, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			return nil, err
		}
		return json.Marshal(f)
	}
	return unserializeJSON(value)
}

func seconds(ttl time.Duration) time.Duration {
	return max(time.Duration((ttl+time.Second-1)/time.Second)*time.Second, time.Second)
}

func (s RedisCacheStore) Get(ctx context.Context, key string) ([]byte, error) {
	value, err := s.values(ctx).Get(ctx, redisPrefix(ctx)+key).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return redisDecode(value)
}

func (s RedisCacheStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	encoded, err := redisEncode(value)
	if err != nil {
		return err
	}
	return s.values(ctx).Set(ctx, redisPrefix(ctx)+key, encoded, seconds(ttl)).Err()
}

// CompareAndSwap swaps under WATCH, comparing decoded values, because PHP
// arrays decode with their keys sorted.
func (s RedisCacheStore) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	encoded, err := redisEncode(value)
	if err != nil {
		return false, err
	}
	client, key := s.values(ctx), redisPrefix(ctx)+key
	if old == nil {
		// Cache::add's SET NX...
		return client.SetNX(ctx, key, encoded, seconds(ttl)).Result()
	}
	swapped := false
	err = client.Watch(ctx, func(tx *goredis.Tx) error {
		current, err := tx.Get(ctx, key).Result()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}
		decoded, err := redisDecode(current)
		if err != nil || !sameJSON(decoded, old) {
			return err
		}
		_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			return p.Set(ctx, key, encoded, seconds(ttl)).Err()
		})
		swapped = err == nil
		return err
	}, key)
	if errors.Is(err, goredis.TxFailedErr) {
		return false, nil
	}
	return swapped, err
}

// incrementExisting is INCRBY, which Cache::increment runs, on a key that
// exists: Laravel for Go's Increment leaves a missing key missing.
var incrementExisting = redis.NewScript(`
if redis.call('exists', KEYS[1]) == 1 then
    return redis.call('incrby', KEYS[1], ARGV[1])
end
return false`)

func (s RedisCacheStore) Increment(ctx context.Context, key string, by int64) (int64, bool, error) {
	n, err := incrementExisting.Run(ctx, s.values(ctx), []string{redisPrefix(ctx) + key}, by).Int64()
	switch {
	case errors.Is(err, redis.Nil):
		return 0, false, nil
	case err != nil && strings.Contains(err.Error(), "not an integer"):
		return 0, false, cache.ErrNotInteger
	case err != nil:
		return 0, false, err
	}
	return n, true, nil
}

func (s RedisCacheStore) Forget(ctx context.Context, key string) error {
	return s.values(ctx).Del(ctx, redisPrefix(ctx)+key).Err()
}

// Flush runs FLUSHDB on the cache connection, as Laravel Classic's
// Cache::flush does, so keep the cache in a database of its own (the
// REDIS_CACHE_DB default, 1).
func (s RedisCacheStore) Flush(ctx context.Context) error {
	return s.values(ctx).FlushDB(ctx).Err()
}

// acquireLock is RedisLock's SET NX EX, extended for an owner that already
// holds the lock, as Laravel for Go's locks expect.
var acquireLock = redis.NewScript(`
local owner = redis.call('get', KEYS[1])
if owner == false then
    redis.call('set', KEYS[1], ARGV[1], 'EX', ARGV[2])
    return 1
elseif owner == ARGV[1] then
    redis.call('expire', KEYS[1], ARGV[2])
    return 1
end
return 0`)

// releaseLock is Laravel Classic's LuaScripts::releaseLock.
var releaseLock = redis.NewScript(`
if redis.call("get",KEYS[1]) == ARGV[1] then
    return redis.call("del",KEYS[1])
else
    return 0
end`)

func (s RedisCacheStore) AcquireLock(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	n, err := acquireLock.Run(ctx, s.locks(ctx), []string{redisPrefix(ctx) + name}, owner, int64(seconds(ttl)/time.Second)).Int64()
	return n == 1, err
}

func (s RedisCacheStore) ReleaseLock(ctx context.Context, name, owner string) (bool, error) {
	key := redisPrefix(ctx) + name
	if owner == "" {
		n, err := s.locks(ctx).Del(ctx, key).Result()
		return n > 0, err
	}
	n, err := releaseLock.Run(ctx, s.locks(ctx), []string{key}, owner).Int64()
	return n > 0, err
}

func (s RedisCacheStore) LockOwner(ctx context.Context, name string) (string, error) {
	owner, err := s.locks(ctx).Get(ctx, redisPrefix(ctx)+name).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return owner, err
}

// RedisQueue is a Laravel for Go queue driver over Laravel Classic's redis
// queue: the list queues:<name> with the sorted sets queues:<name>:delayed
// and :reserved, moved with Laravel Classic's own Lua scripts, on
// REDIS_QUEUE_CONNECTION (default). A reserved job stays reserved for
// REDIS_QUEUE_RETRY_AFTER seconds (90) between renewals. As with Queue,
// route the jobs that moved to a queue only the Go worker takes.
type RedisQueue struct {
	// FailedTable is Laravel Classic's failed_jobs table, where Laravel
	// Classic keeps failures for every queue driver, and Connection its name
	// for the queue connection.
	FailedTable, Connection string
}

func (RedisQueue) client(ctx context.Context) redis.Client {
	return redis.Connection(ctx, env("REDIS_QUEUE_CONNECTION", "default"))
}

func (RedisQueue) keys(ctx context.Context, name string) (list, delayed, reserved, notify string) {
	list = redisPrefix(ctx) + "queues:" + name
	return list, list + ":delayed", list + ":reserved", list + ":notify"
}

func retryAfter() time.Duration {
	n, err := strconv.Atoi(env("REDIS_QUEUE_RETRY_AFTER", "90"))
	if err != nil {
		n = 90
	}
	return time.Duration(n) * time.Second
}

// Laravel Classic's LuaScripts::push, ::pop and ::migrateExpiredJobs.
var (
	pushJob = redis.NewScript(`
redis.call('rpush', KEYS[1], ARGV[1])
redis.call('rpush', KEYS[2], 1)`)
	popJob = redis.NewScript(`
local job = redis.call('lpop', KEYS[1])
local reserved = false

if(job ~= false) then
    reserved = cjson.decode(job)
    reserved['attempts'] = reserved['attempts'] + 1
    reserved = cjson.encode(reserved)
    redis.call('zadd', KEYS[2], ARGV[1], reserved)
    redis.call('lpop', KEYS[3])
end

return {job, reserved}`)
	migrateJobs = redis.NewScript(`
local val = redis.call('zrangebyscore', KEYS[1], '-inf', ARGV[1], 'limit', 0, ARGV[2])

if(next(val) ~= nil) then
    redis.call('zremrangebyrank', KEYS[1], 0, #val - 1)

    for i = 1, #val, 100 do
        redis.call('rpush', KEYS[2], unpack(val, i, math.min(i+99, #val)))
        for j = i, math.min(i+99, #val) do
            redis.call('rpush', KEYS[3], 1)
        end
    end
end

return val`)
	// clearQueue is LuaScripts::clear.
	clearQueue = redis.NewScript(`
local size = redis.call('llen', KEYS[1]) + redis.call('zcard', KEYS[2]) + redis.call('zcard', KEYS[3])
redis.call('del', KEYS[1], KEYS[2], KEYS[3], KEYS[4])
return size`)
)

// Push stores Laravel for Go's payload with the attempts count Laravel
// Classic's pop script increments.
func (q RedisQueue) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return err
	}
	if _, ok := fields["attempts"]; !ok {
		fields["attempts"] = json.RawMessage("0")
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	list, delayed, _, notify := q.keys(ctx, name)
	if delay > 0 {
		return q.client(ctx).ZAdd(ctx, delayed, redis.Z{Score: float64(time.Now().Add(delay).Unix()), Member: string(payload)}).Err()
	}
	// The script returns nothing, which go-redis reports as Nil...
	if err := pushJob.Run(ctx, q.client(ctx), []string{list, notify}, string(payload)).Err(); !errors.Is(err, redis.Nil) {
		return err
	}
	return nil
}

// Reserve does what Laravel Classic's RedisQueue::pop does: it moves due
// delayed jobs and lapsed reservations back onto the queue, then pops the
// first job onto the reserved set.
func (q RedisQueue) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	client := q.client(ctx)
	for _, name := range queues {
		list, delayed, reserved, notify := q.keys(ctx, name)
		now := time.Now().Unix()
		for _, from := range []string{delayed, reserved} {
			if err := migrateJobs.Run(ctx, client, []string{from, list, notify}, now, -1).Err(); err != nil && !errors.Is(err, redis.Nil) {
				return nil, err
			}
		}
		result, err := popJob.Run(ctx, client, []string{list, reserved, notify}, time.Now().Add(retryAfter()).Unix()).Slice()
		if err != nil {
			return nil, err
		}
		original, _ := result[0].(string)
		if original == "" {
			continue
		}
		member, _ := result[1].(string)
		var meta struct {
			Attempts  int   `json:"attempts"`
			CreatedAt int64 `json:"createdAt"`
		}
		_ = json.Unmarshal([]byte(member), &meta)
		job := &redisJob{q: q, queue: name, reservedKey: reserved, member: member, original: original, attempts: meta.Attempts}
		job.payload, job.uuid, job.translateErr = toGoPayload(ctx, []byte(original), meta.CreatedAt)
		return job, nil
	}
	return nil, nil
}

func (q RedisQueue) Clear(ctx context.Context, name string) (int64, error) {
	list, delayed, reserved, notify := q.keys(ctx, name)
	return clearQueue.Run(ctx, q.client(ctx), []string{list, delayed, reserved, notify}).Int64()
}

type redisJob struct {
	q                  RedisQueue
	queue, reservedKey string
	member, original   string
	payload            []byte
	uuid               string
	attempts           int
	translateErr       error
}

func (j *redisJob) Queue() string { return j.queue }
func (j *redisJob) Attempts() int { return j.attempts }

func (j *redisJob) Payload() []byte {
	if j.translateErr != nil {
		return failurePayload(j.uuid, j.translateErr)
	}
	return j.payload
}

// Renew pushes the reservation's expiry out by retry_after while the job is
// still reserved.
var renewJob = redis.NewScript(`
if redis.call('zscore', KEYS[1], ARGV[2]) then
    redis.call('zadd', KEYS[1], ARGV[1], ARGV[2])
    return 1
end
return 0`)

// releaseJob is LuaScripts::release, for a job this worker still holds.
var releaseJob = redis.NewScript(`
if redis.call('zrem', KEYS[2], ARGV[1]) == 1 then
    redis.call('zadd', KEYS[1], ARGV[2], ARGV[1])
    return 1
end
return 0`)

func (j *redisJob) Renew(ctx context.Context) (bool, error) {
	n, err := renewJob.Run(ctx, j.q.client(ctx), []string{j.reservedKey}, time.Now().Add(retryAfter()).Unix(), j.member).Int64()
	return n == 1, err
}

func (j *redisJob) Delete(ctx context.Context) (bool, error) {
	n, err := j.q.client(ctx).ZRem(ctx, j.reservedKey, j.member).Result()
	return n > 0, err
}

func (j *redisJob) Release(ctx context.Context, delay time.Duration) (bool, error) {
	_, delayed, _, _ := j.q.keys(ctx, j.queue)
	n, err := releaseJob.Run(ctx, j.q.client(ctx), []string{delayed, j.reservedKey}, j.member, time.Now().Add(delay).Unix()).Int64()
	return n == 1, err
}

// Fail moves the job to Laravel Classic's failed_jobs, with the payload it
// was queued with, as RedisJob's raw body.
func (j *redisJob) Fail(ctx context.Context, cause error) (bool, error) {
	n, err := j.q.client(ctx).ZRem(ctx, j.reservedKey, j.member).Result()
	if err != nil || n == 0 {
		return false, err
	}
	connection := cmp.Or(j.q.Connection, "redis")
	return true, recordFailed(ctx, cmp.Or(j.q.FailedTable, "failed_jobs"), connection, j.queue, j.uuid, j.original, cause)
}
