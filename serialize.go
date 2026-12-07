package classic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// serializeJSON writes a JSON value in PHP's serialize() format, as Laravel
// Classic stores cache values: objects become associative arrays in their
// key order, and arrays become lists.
func serializeJSON(data []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var b strings.Builder
	if err := serializeNext(dec, &b); err != nil {
		return "", err
	}
	if dec.More() {
		return "", fmt.Errorf("classic: trailing data after the JSON value")
	}
	return b.String(), nil
}

func serializeNext(dec *json.Decoder, b *strings.Builder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok := tok.(type) {
	case nil:
		b.WriteString("N;")
	case bool:
		if tok {
			b.WriteString("b:1;")
		} else {
			b.WriteString("b:0;")
		}
	case json.Number:
		if n, err := tok.Int64(); err == nil {
			fmt.Fprintf(b, "i:%d;", n)
		} else {
			f, err := tok.Float64()
			if err != nil {
				return err
			}
			fmt.Fprintf(b, "d:%s;", strconv.FormatFloat(f, 'g', -1, 64))
		}
	case string:
		serializeString(b, tok)
	case json.Delim:
		// Elements are written to a buffer first: PHP puts the count before them.
		var items strings.Builder
		n := 0
		for dec.More() {
			if tok == '{' {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				serializeKey(&items, key.(string))
			} else {
				fmt.Fprintf(&items, "i:%d;", n)
			}
			if err := serializeNext(dec, &items); err != nil {
				return err
			}
			n++
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
		fmt.Fprintf(b, "a:%d:{%s}", n, items.String())
	}
	return nil
}

func serializeString(b *strings.Builder, s string) {
	fmt.Fprintf(b, "s:%d:\"%s\";", len(s), s)
}

// serializeKey writes an array key the way PHP stores it: a decimal integer
// string such as "5" becomes the integer key 5.
func serializeKey(b *strings.Builder, key string) {
	if n, err := strconv.ParseInt(key, 10, 64); err == nil && strconv.FormatInt(n, 10) == key {
		fmt.Fprintf(b, "i:%d;", n)
		return
	}
	serializeString(b, key)
}

// unserializeJSON reads a value Laravel Classic serialized as JSON. Objects
// become their properties (a Carbon date becomes an RFC 3339 string, an enum
// its case name), as queued jobs read them.
func unserializeJSON(data string) ([]byte, error) {
	value, err := unserialize(data)
	if err != nil {
		return nil, err
	}
	return json.Marshal(jobValue(value))
}
