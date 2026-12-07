package classic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/db"
)

// CacheStore is a Laravel for Go cache store over Laravel Classic's cache
// and cache_locks tables, so both apps read and write the same entries:
// values are PHP-serialized, as Cache::put stores them, and expirations are
// Unix seconds. Give Go the same key prefix as Laravel Classic (see
// CachePrefix) so the two name keys alike.
type CacheStore struct {
	// Table and LockTable are Laravel Classic's cache and cache_locks tables.
	Table, LockTable string
}

// forever is how far ahead Laravel Classic's Cache::forever expires, which
// also caps Go's longer TTLs.
const forever = 315360000 * time.Second

// CachePrefix is Laravel Classic's default cache key prefix for an app
// named name: Str::slug(APP_NAME).'-cache-'.
func CachePrefix(name string) string {
	return slug(name) + "-cache-"
}

// slug is Str::slug for the ASCII names apps use: lowercase letters and
// digits, with runs of anything else as one dash.
func slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if ('a' <= r && r <= 'z') || ('0' <= r && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
		} else {
			dash = true
		}
	}
	return b.String()
}

func expiresAt(ttl time.Duration) int64 {
	return time.Now().Add(min(ttl, forever) + time.Second - 1).Unix()
}

// encode serializes a Go cache value for Laravel Classic, base64-encoding
// it when it holds a NUL byte, as Laravel Classic does on PostgreSQL.
func encode(value []byte) (string, error) {
	s, err := serializeJSON(value)
	if err == nil && strings.Contains(s, "\x00") {
		s = base64.StdEncoding.EncodeToString([]byte(s))
	}
	return s, err
}

func decode(value string) ([]byte, error) {
	if !strings.ContainsAny(value, ":;") {
		raw, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, err
		}
		value = string(raw)
	}
	return unserializeJSON(value)
}

func (s CacheStore) live(key string) *db.Query {
	return db.Table(s.Table).Where("key", "=", key).Where("expiration", ">", time.Now().Unix())
}

func (s CacheStore) Get(ctx context.Context, key string) ([]byte, error) {
	values, err := s.live(key).Pluck[string](ctx, "value")
	if err != nil || len(values) == 0 {
		return nil, err
	}
	return decode(values[0])
}

func (s CacheStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	encoded, err := encode(value)
	if err != nil {
		return err
	}
	_, err = db.Table(s.Table).Upsert(ctx, []db.Values{{"key": key, "value": encoded, "expiration": expiresAt(ttl)}}, []string{"key"}, nil)
	return err
}

func (s CacheStore) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	encoded, err := encode(value)
	if err != nil {
		return false, err
	}
	row := db.Values{"value": encoded, "expiration": expiresAt(ttl)}
	if old == nil {
		// Absent, or present but expired...
		inserted, err := db.Table(s.Table).InsertOrIgnore(ctx, db.Values{"key": key, "value": encoded, "expiration": row["expiration"]})
		if err != nil || inserted > 0 {
			return inserted > 0, err
		}
		n, err := db.Table(s.Table).Where("key", "=", key).Where("expiration", "<=", time.Now().Unix()).Update(ctx, row)
		return n > 0, err
	}
	// PHP arrays decode with their keys sorted, so compare decoded values,
	// not bytes, under a row lock.
	return db.TransactionValue(ctx, func(ctx context.Context) (bool, error) {
		values, err := s.live(key).LockForUpdate().Pluck[string](ctx, "value")
		if err != nil || len(values) == 0 {
			return false, err
		}
		current, err := decode(values[0])
		if err != nil {
			return false, err
		}
		if !sameJSON(current, old) {
			return false, nil
		}
		_, err = db.Table(s.Table).Where("key", "=", key).Update(ctx, row)
		return err == nil, err
	})
}

func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// Increment adds by to an integer entry, which Laravel Classic stores as
// i:N; (or a numeric string), keeping its expiration, as Cache::increment
// does.
func (s CacheStore) Increment(ctx context.Context, key string, by int64) (int64, bool, error) {
	type result struct {
		n  int64
		ok bool
	}
	r, err := db.TransactionValue(ctx, func(ctx context.Context) (result, error) {
		values, err := s.live(key).LockForUpdate().Pluck[string](ctx, "value")
		if err != nil || len(values) == 0 {
			return result{}, err
		}
		current, err := decode(values[0])
		if err != nil {
			return result{}, err
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(current))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return result{}, err
		}
		var n int64
		switch v := v.(type) {
		case json.Number:
			if n, err = v.Int64(); err != nil {
				return result{}, cache.ErrNotInteger
			}
		case string:
			if n, err = strconv.ParseInt(strings.TrimSpace(v), 10, 64); err != nil {
				return result{}, cache.ErrNotInteger
			}
		default:
			return result{}, cache.ErrNotInteger
		}
		n += by
		_, err = db.Table(s.Table).Where("key", "=", key).Update(ctx, db.Values{"value": "i:" + strconv.FormatInt(n, 10) + ";"})
		return result{n, true}, err
	})
	return r.n, r.ok, err
}

func (s CacheStore) Forget(ctx context.Context, key string) error {
	_, err := db.Table(s.Table).Where("key", "=", key).Delete(ctx)
	return err
}

// Flush empties the cache table, as Cache::flush does on Laravel Classic's
// database store, for both apps.
func (s CacheStore) Flush(ctx context.Context) error {
	_, err := db.Table(s.Table).Delete(ctx)
	return err
}

// Prune deletes expired entries and locks.
func (s CacheStore) Prune(ctx context.Context) error {
	now := time.Now().Unix()
	if _, err := db.Table(s.Table).Where("expiration", "<=", now).Delete(ctx); err != nil {
		return err
	}
	_, err := db.Table(s.LockTable).Where("expiration", "<=", now).Delete(ctx)
	return err
}

// AcquireLock takes the lock the way Laravel Classic's DatabaseLock does, so
// a lock held by either app blocks the other.
func (s CacheStore) AcquireLock(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	expires := expiresAt(ttl)
	inserted, err := db.Table(s.LockTable).InsertOrIgnore(ctx, db.Values{"key": name, "owner": owner, "expiration": expires})
	if err != nil || inserted > 0 {
		return inserted > 0, err
	}
	n, err := db.Table(s.LockTable).Where("key", "=", name).
		WhereRaw("(owner = ? or expiration <= ?)", owner, time.Now().Unix()).
		Update(ctx, db.Values{"owner": owner, "expiration": expires})
	return n > 0, err
}

func (s CacheStore) ReleaseLock(ctx context.Context, name, owner string) (bool, error) {
	q := db.Table(s.LockTable).Where("key", "=", name)
	if owner != "" {
		q = q.Where("owner", "=", owner)
	}
	n, err := q.Delete(ctx)
	return n > 0, err
}

func (s CacheStore) LockOwner(ctx context.Context, name string) (string, error) {
	owners, err := db.Table(s.LockTable).Where("key", "=", name).Where("expiration", ">", time.Now().Unix()).Pluck[string](ctx, "owner")
	if err != nil || len(owners) == 0 {
		return "", err
	}
	return owners[0], nil
}
