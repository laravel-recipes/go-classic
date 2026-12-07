package classic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/session"
)

// SessionStore keeps Laravel for Go's sessions in Laravel Classic's sessions
// table, in Laravel Classic's format, so a visitor keeps one session (and one
// login) while their requests move between Go and PHP routes. Register it as
// a session store and select it with SESSION_DRIVER. It uses the table and
// lifetime of the session configuration (SESSION_TABLE, SESSION_LIFETIME).
type SessionStore struct{}

// Read loads the session row and translates its payload for Laravel for Go.
func (s SessionStore) Read(ctx context.Context, id string) ([]byte, error) {
	type row struct {
		Payload      string
		LastActivity int64
	}
	rows, err := db.Table(config.From(ctx).Session.Table).Select("payload", "last_activity").Where("id", "=", id).Get[row](ctx)
	if err != nil || len(rows) == 0 || rows[0].LastActivity < idleSince(ctx) {
		return nil, err
	}

	// DatabaseSessionHandler stores base64_encode(json_encode($attributes)).
	raw, err := base64.StdEncoding.DecodeString(rows[0].Payload)
	if err != nil {
		return nil, fmt.Errorf("classic: session %s isn't base64: %w", id, err)
	}
	return payloadToGo(ctx, raw)
}

// payloadToGo translates Laravel Classic's session payload, the JSON of its
// attributes, into Laravel for Go's.
func payloadToGo(ctx context.Context, raw []byte) ([]byte, error) {
	attributes := map[string]any{}
	if err := json.Unmarshal(raw, &attributes); err != nil {
		return nil, fmt.Errorf("classic: session payload isn't JSON; set session.serialization to json in Laravel Classic: %w", err)
	}
	payload, err := toGo(ctx, attributes, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(payload)
}

// payloadToClassic is payloadToGo in reverse.
func payloadToClassic(ctx context.Context, encoded []byte) ([]byte, error) {
	var payload goPayload
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return nil, err
	}
	attributes, err := toClassic(ctx, payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(attributes)
}

// Write translates the payload to Laravel Classic's format and saves the row,
// with the same columns DatabaseSessionHandler writes.
func (s SessionStore) Write(ctx context.Context, id string, encoded []byte, write session.Write) error {
	raw, err := payloadToClassic(ctx, encoded)
	if err != nil {
		return err
	}

	row := db.Values{
		"payload":       base64.StdEncoding.EncodeToString(raw),
		"last_activity": time.Now().Unix(),
		"ip_address":    nullable(write.IP),
		"user_agent":    nullable(write.UserAgent),
		"user_id":       nullable(write.UserID),
	}
	if write.Existing {
		_, err := db.Table(config.From(ctx).Session.Table).Where("id", "=", id).Update(ctx, row)
		return err
	}
	row["id"] = id
	_, err = db.Table(config.From(ctx).Session.Table).Upsert(ctx, []db.Values{row}, []string{"id"}, nil)
	return err
}

// Destroy deletes the session row.
func (s SessionStore) Destroy(ctx context.Context, id string) error {
	_, err := db.Table(config.From(ctx).Session.Table).Where("id", "=", id).Delete(ctx)
	return err
}

// DestroyOthers logs a user out of their other devices.
func (s SessionStore) DestroyOthers(ctx context.Context, userID, except string) error {
	_, err := db.Table(config.From(ctx).Session.Table).Where("user_id", "=", userID).Where("id", "<>", except).Delete(ctx)
	return err
}

// CollectGarbage deletes expired sessions.
func (s SessionStore) CollectGarbage(ctx context.Context) error {
	_, err := db.Table(config.From(ctx).Session.Table).Where("last_activity", "<", idleSince(ctx)).Delete(ctx)
	return err
}

func idleSince(ctx context.Context) int64 {
	return time.Now().Add(-config.From(ctx).Session.Lifetime).Unix()
}

// goPayload is Laravel for Go's session payload.
type goPayload struct {
	Token       string         `json:"token"`
	Data        map[string]any `json:"data"`
	FlashNew    []string       `json:"flash_new"`
	FlashOld    []string       `json:"flash_old"`
	PreviousURL string         `json:"previous_url"`
}

// goFieldError is how Laravel for Go stores one field of a flashed error bag.
type goFieldError struct {
	Field    string
	Messages []string
}

// toGo moves Laravel Classic's bookkeeping keys (_token, _flash, _previous)
// out of the session data, and renames the login keys. raw is the payload's
// JSON, read again where the order of an object's keys matters.
func toGo(ctx context.Context, attributes map[string]any, raw []byte) (goPayload, error) {
	payload := goPayload{Data: attributes}

	payload.Token, _ = attributes["_token"].(string)
	delete(attributes, "_token")
	if flash, ok := attributes["_flash"].(map[string]any); ok {
		payload.FlashNew, payload.FlashOld = keyList(flash["new"]), keyList(flash["old"])
	}
	delete(attributes, "_flash")
	if previous, ok := attributes["_previous"].(map[string]any); ok {
		payload.PreviousURL, _ = previous["url"].(string)
	}
	delete(attributes, "_previous")

	if bags, ok := attributes["errors"].(map[string]any); ok {
		attributes["errors"] = errorsToGo(bags, raw)
	}

	if id, ok := attributes[loginKey]; ok {
		delete(attributes, loginKey)
		userID := fmt.Sprint(id)
		if n, ok := id.(float64); ok {
			userID = strconv.FormatInt(int64(n), 10)
		}
		fingerprint, err := fingerprintToGo(ctx, userID, attributes[passwordHashKey])
		if err != nil {
			return goPayload{}, err
		}
		attributes["_auth"] = map[string]any{"web": map[string]any{"id": userID, "fingerprint": fingerprint}}
	}
	delete(attributes, passwordHashKey)

	return payload, nil
}

// toClassic is toGo in reverse.
func toClassic(ctx context.Context, payload goPayload) (map[string]any, error) {
	attributes := payload.Data
	if attributes == nil {
		attributes = map[string]any{}
	}
	attributes["_token"] = payload.Token
	attributes["_flash"] = map[string]any{"new": nonNil(payload.FlashNew), "old": nonNil(payload.FlashOld)}
	if payload.PreviousURL != "" {
		attributes["_previous"] = map[string]any{"url": payload.PreviousURL}
	}

	if bags, ok := attributes["errors"].(map[string]any); ok {
		attributes["errors"] = errorsToClassic(bags)
	}

	auth, _ := attributes["_auth"].(map[string]any)
	web, _ := auth["web"].(map[string]any)
	delete(attributes, "_auth")
	if id, ok := web["id"].(string); ok && id != "" {
		// Laravel Classic keeps integer keys as numbers.
		if n, err := strconv.ParseInt(id, 10, 64); err == nil {
			attributes[loginKey] = n
		} else {
			attributes[loginKey] = id
		}
		fingerprint, _ := web["fingerprint"].(string)
		hash, err := fingerprintToClassic(ctx, id, fingerprint)
		if err != nil {
			return nil, err
		}
		if hash != "" {
			attributes[passwordHashKey] = hash
		}
	}

	return attributes, nil
}

func fingerprintToGo(ctx context.Context, userID string, classic any) (string, error) {
	hash, _ := classic.(string)
	password, err := passwordOf(ctx, userID)
	if err != nil || password == "" {
		return "", err
	}
	sigs, err := signaturesFrom(ctx)
	if err != nil {
		return "", err
	}
	if hash == "" {
		// Laravel Classic only stores the hash at login, so a session that
		// logged in before it did is trusted, as Laravel Classic trusts it.
		return sign(sigs.goKey, password), nil
	}
	return sigs.toGo(password, hash), nil
}

func fingerprintToClassic(ctx context.Context, userID, fingerprint string) (string, error) {
	password, err := passwordOf(ctx, userID)
	if err != nil || password == "" {
		return "", err
	}
	sigs, err := signaturesFrom(ctx)
	if err != nil {
		return "", err
	}
	return sigs.toClassic(password, fingerprint), nil
}

// errorsToGo converts Laravel Classic's flashed ViewErrorBag,
// {"bag": {"format": ":message", "messages": {"field": ["..."]}}}, into Laravel
// for Go's {"bag": [{"Field": "field", "Messages": ["..."]}]}, keeping the
// fields in the order Laravel Classic wrote them.
func errorsToGo(bags map[string]any, raw []byte) map[string]any {
	var ordered struct {
		Errors map[string]struct {
			Messages orderedMessages `json:"messages"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(raw, &ordered)

	out := make(map[string]any, len(bags))
	for name := range bags {
		fields := []any{}
		for _, field := range ordered.Errors[name].Messages {
			fields = append(fields, map[string]any{"Field": field.Field, "Messages": field.Messages})
		}
		out[name] = fields
	}
	return out
}

func errorsToClassic(bags map[string]any) map[string]any {
	out := make(map[string]any, len(bags))
	for name, value := range bags {
		var fields []goFieldError
		encoded, _ := json.Marshal(value)
		_ = json.Unmarshal(encoded, &fields)
		out[name] = map[string]any{"format": ":message", "messages": orderedMessages(fields)}
	}
	return out
}

// orderedMessages is a JSON object of field names to messages that keeps its
// keys in order.
type orderedMessages []goFieldError

func (m *orderedMessages) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if _, err := dec.Token(); err != nil {
		return err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		var messages []string
		if err := dec.Decode(&messages); err != nil {
			return err
		}
		*m = append(*m, goFieldError{Field: fmt.Sprint(key), Messages: messages})
	}
	return nil
}

func (m orderedMessages) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, field := range m {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(field.Field)
		messages, _ := json.Marshal(nonNil(field.Messages))
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(messages)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// keyList reads a JSON list of keys. PHP's array_diff keeps indexes, so
// json_encode can write the list as an object.
func keyList(value any) []string {
	var keys []string
	switch list := value.(type) {
	case []any:
		for _, k := range list {
			keys = append(keys, fmt.Sprint(k))
		}
	case map[string]any:
		for _, k := range list {
			keys = append(keys, fmt.Sprint(k))
		}
	}
	return keys
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}
