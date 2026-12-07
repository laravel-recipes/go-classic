package classic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.laravel.com/crypt"
	"go.laravel.com/db"
	"go.laravel.com/queue"
)

// Queue is a Laravel for Go queue driver over Laravel Classic's jobs table,
// so Go workers can run jobs the PHP app dispatches. Laravel for Go's worker
// sees each Laravel Classic job as a Go job named after the PHP class, so a
// Go job whose JobName is "App\Jobs\SendInvoice" runs App\Jobs\SendInvoice's
// jobs. Jobs Go dispatches are stored in Laravel for Go's own payload format
// in the same table.
//
// Give the moved jobs a queue of their own (Queue::route in Laravel Classic)
// and run the Go worker on it, so the PHP worker never reserves them.
type Queue struct {
	// Table and FailedTable are Laravel Classic's jobs and failed_jobs tables.
	Table, FailedTable string
	// Connection is Laravel Classic's name for its queue connection, recorded
	// on failed jobs so `php artisan queue:retry` can push them back.
	Connection string
}

func (q Queue) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	now := time.Now()
	return db.Table(q.Table).Insert(ctx, db.Values{
		"queue":        name,
		"payload":      string(payload),
		"attempts":     0,
		"available_at": now.Add(delay).Unix(),
		"created_at":   now.Unix(),
	})
}

// Reserve claims the oldest available job the way Laravel Classic's
// DatabaseQueue does: an unreserved job that is due, or one whose
// reservation lapsed.
func (q Queue) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	for _, name := range queues {
		job, err := db.TransactionValue(ctx, func(ctx context.Context) (*reservedJob, error) {
			type row struct {
				ID        int64
				Payload   string
				Attempts  int
				CreatedAt int64
			}
			now := time.Now().Unix()
			rows, err := db.Table(q.Table).
				Select("id", "payload", "attempts", "created_at").
				Where("queue", "=", name).
				WhereRaw("((reserved_at is null and available_at <= ?) or reserved_at <= ?)", now, now-int64(queue.Lease/time.Second)).
				OrderBy("id").Limit(1).SkipLocked().
				Get[row](ctx)
			if err != nil || len(rows) == 0 {
				return nil, err
			}
			r := rows[0]
			if _, err := db.Table(q.Table).Where("id", "=", r.ID).Update(ctx, db.Values{"reserved_at": now, "attempts": r.Attempts + 1}); err != nil {
				return nil, err
			}
			return &reservedJob{q: q, id: r.ID, queue: name, original: r.Payload, attempts: r.Attempts + 1, reservedAt: now, createdAt: r.CreatedAt}, nil
		})
		if err != nil || job == nil {
			if err != nil {
				return nil, err
			}
			continue
		}
		// A payload Go can't translate still returns, so the worker fails it
		// into failed_jobs instead of retrying it forever...
		job.payload, job.uuid, job.translateErr = toGoPayload(ctx, []byte(job.original), job.createdAt)
		return job, nil
	}
	return nil, nil
}

func (q Queue) Clear(ctx context.Context, name string) (int64, error) {
	return db.Table(q.Table).Where("queue", "=", name).Delete(ctx)
}

type reservedJob struct {
	q          Queue
	id         int64
	queue      string
	original   string
	payload    []byte
	uuid       string
	attempts   int
	reservedAt int64
	createdAt  int64

	translateErr error
}

func (j *reservedJob) Queue() string { return j.queue }
func (j *reservedJob) Attempts() int { return j.attempts }

func (j *reservedJob) Payload() []byte {
	if j.translateErr != nil {
		return failurePayload(j.uuid, j.translateErr)
	}
	return j.payload
}

func (j *reservedJob) owned(ctx context.Context) *db.Query {
	return db.Table(j.q.Table).Where("id", "=", j.id).Where("reserved_at", "=", j.reservedAt)
}

func (j *reservedJob) Renew(ctx context.Context) (bool, error) {
	now := time.Now().Unix()
	n, err := j.owned(ctx).Update(ctx, db.Values{"reserved_at": now})
	if n > 0 {
		j.reservedAt = now
	}
	return n > 0, err
}

func (j *reservedJob) Delete(ctx context.Context) (bool, error) {
	n, err := j.owned(ctx).Delete(ctx)
	return n > 0, err
}

func (j *reservedJob) Release(ctx context.Context, delay time.Duration) (bool, error) {
	n, err := j.owned(ctx).Update(ctx, db.Values{"reserved_at": nil, "available_at": time.Now().Add(delay).Unix()})
	return n > 0, err
}

// Fail moves the job to Laravel Classic's failed_jobs with its original
// payload, where `php artisan queue:failed` lists it.
func (j *reservedJob) Fail(ctx context.Context, cause error) (bool, error) {
	return db.TransactionValue(ctx, func(ctx context.Context) (bool, error) {
		n, err := j.owned(ctx).Delete(ctx)
		if err != nil || n == 0 {
			return false, err
		}
		return true, recordFailed(ctx, j.q.FailedTable, j.q.Connection, j.queue, j.uuid, j.original, cause)
	})
}

// failurePayload stands in for a payload Go couldn't translate: its job name
// is unknown, so the worker fails the job with the error as its message
// instead of retrying it forever.
func failurePayload(uuid string, err error) []byte {
	return fmt.Appendf(nil, `{"version":1,"id":%q,"job":%q,"data":{}}`, uuid, err.Error())
}

// recordFailed adds a job to Laravel Classic's failed_jobs table, which
// keeps failures for every queue driver.
func recordFailed(ctx context.Context, table, connection, queue, uuid, payload string, cause error) error {
	return db.Table(table).Insert(ctx, db.Values{
		"uuid":       uuid,
		"connection": connection,
		"queue":      queue,
		"payload":    payload,
		"exception":  cause.Error(),
		"failed_at":  time.Now().UTC(),
	})
}

// toGoPayload turns a Laravel Classic job payload into Laravel for Go's,
// and returns the job's UUID. A payload Go stored passes through.
func toGoPayload(ctx context.Context, raw []byte, createdAt int64) ([]byte, string, error) {
	var classic struct {
		Version     int    `json:"version"`
		ID          string `json:"id"`
		UUID        string `json:"uuid"`
		DisplayName string `json:"displayName"`
		Data        struct {
			Command string `json:"command"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &classic); err != nil {
		return nil, "", err
	}
	if classic.Version != 0 {
		return raw, classic.ID, nil
	}

	command := classic.Data.Command
	if !strings.HasPrefix(command, "O:") {
		// ShouldBeEncrypted jobs store encrypt(serialize($job))...
		encrypter, err := crypt.From(ctx)
		if err != nil {
			return nil, classic.UUID, err
		}
		if command, err = encrypter.DecryptString(command); err != nil {
			return nil, classic.UUID, err
		}
		if inner, err := unserialize(command); err == nil {
			if s, ok := inner.(string); ok {
				command = s
			}
		}
	}
	value, err := unserialize(command)
	if err != nil {
		return nil, classic.UUID, err
	}
	object, ok := value.(phpObject)
	if !ok {
		return nil, classic.UUID, fmt.Errorf("the job %s isn't a serialized object", classic.DisplayName)
	}

	data := make(map[string]any, len(object.Properties))
	for name, v := range object.Properties {
		data[name] = jobValue(v)
	}
	encoded, err := json.Marshal(map[string]any{
		"version":       1,
		"id":            classic.UUID,
		"job":           classic.DisplayName,
		"data":          data,
		"dispatched_at": createdAt,
	})
	return encoded, classic.UUID, err
}

// jobValue converts a property of a serialized job for a Go job's field. A
// model (SerializesModels' ModelIdentifier) becomes its ID, as Laravel for
// Go stores `queue:"model"` fields, and a Carbon date becomes RFC 3339.
func jobValue(v any) any {
	switch v := v.(type) {
	case phpObject:
		if v.Class == `Illuminate\Contracts\Database\ModelIdentifier` {
			return jobValue(v.Properties["id"])
		}
		if date, ok := v.Properties["date"].(string); ok {
			if t, ok := phpDate(date, v.Properties["timezone"]); ok {
				return t.Format(time.RFC3339Nano)
			}
		}
		out := make(map[string]any, len(v.Properties))
		for name, p := range v.Properties {
			out[name] = jobValue(p)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = jobValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = jobValue(item)
		}
		return out
	}
	return v
}

func phpDate(date string, timezone any) (time.Time, bool) {
	location := time.UTC
	if name, ok := timezone.(string); ok {
		if loc, err := time.LoadLocation(name); err == nil {
			location = loc
		}
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05.999999", date, location)
	return t, err == nil
}
