package classic

import (
	"fmt"
	"strconv"
	"strings"
)

// phpObject is an object read by unserialize: its class and its properties,
// with PHP's visibility markers removed from the property names.
type phpObject struct {
	Class      string
	Properties map[string]any
}

// unserialize reads the subset of PHP's serialize() format that queued jobs
// use: null, booleans, integers, floats, strings, arrays, and objects.
// Arrays with keys 0..n-1 become []any, other arrays map[string]any.
func unserialize(data string) (any, error) {
	p := &phpParser{data: data}
	value, err := p.value()
	if err != nil {
		return nil, err
	}
	if p.pos != len(data) {
		return nil, fmt.Errorf("classic: trailing data at offset %d", p.pos)
	}
	return value, nil
}

type phpParser struct {
	data string
	pos  int
}

func (p *phpParser) value() (any, error) {
	if p.pos >= len(p.data) {
		return nil, p.fail("unexpected end")
	}
	kind := p.data[p.pos]
	switch kind {
	case 'N':
		return nil, p.expect("N;")
	case 'b':
		p.pos += 2
		raw, err := p.until(';')
		return raw == "1", err
	case 'i':
		p.pos += 2
		raw, err := p.until(';')
		if err != nil {
			return nil, err
		}
		return strconv.ParseInt(raw, 10, 64)
	case 'd':
		p.pos += 2
		raw, err := p.until(';')
		if err != nil {
			return nil, err
		}
		return strconv.ParseFloat(raw, 64)
	case 's':
		p.pos += 2
		s, err := p.lengthPrefixed()
		if err != nil {
			return nil, err
		}
		return s, p.expect(";")
	case 'a':
		p.pos += 2
		return p.array()
	case 'E':
		// A backed or pure enum, "Class:Case"; the job sees the case name...
		p.pos += 2
		s, err := p.lengthPrefixed()
		if err != nil {
			return nil, err
		}
		_, name, _ := strings.Cut(s, ":")
		return name, p.expect(";")
	case 'O':
		p.pos += 2
		class, err := p.lengthPrefixed()
		if err != nil {
			return nil, err
		}
		if err := p.expect(":"); err != nil {
			return nil, err
		}
		props, err := p.array()
		if err != nil {
			return nil, err
		}
		object := phpObject{Class: class, Properties: map[string]any{}}
		switch props := props.(type) {
		case map[string]any:
			for name, v := range props {
				object.Properties[propertyName(name)] = v
			}
		case []any:
			for i, v := range props {
				object.Properties[strconv.Itoa(i)] = v
			}
		}
		return object, nil
	}
	return nil, p.fail(fmt.Sprintf("unsupported type %q", kind))
}

// array reads "n:{key;value...}" after its "a:" prefix.
func (p *phpParser) array() (any, error) {
	raw, err := p.until(':')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return nil, p.fail("bad array length")
	}
	if err := p.expect("{"); err != nil {
		return nil, err
	}
	keys := make([]string, 0, n)
	values := make([]any, 0, n)
	sequential := true
	for i := range n {
		key, err := p.value()
		if err != nil {
			return nil, err
		}
		value, err := p.value()
		if err != nil {
			return nil, err
		}
		if k, ok := key.(int64); !ok || k != int64(i) {
			sequential = false
		}
		keys = append(keys, fmt.Sprint(key))
		values = append(values, value)
	}
	if err := p.expect("}"); err != nil {
		return nil, err
	}
	if sequential {
		return values, nil
	}
	m := make(map[string]any, n)
	for i, k := range keys {
		m[k] = values[i]
	}
	return m, nil
}

// lengthPrefixed reads `len:"bytes"`.
func (p *phpParser) lengthPrefixed() (string, error) {
	raw, err := p.until(':')
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(raw)
	if err != nil || p.pos+n+2 > len(p.data) || p.data[p.pos] != '"' || p.data[p.pos+n+1] != '"' {
		return "", p.fail("bad string")
	}
	s := p.data[p.pos+1 : p.pos+1+n]
	p.pos += n + 2
	return s, nil
}

func (p *phpParser) until(b byte) (string, error) {
	end := strings.IndexByte(p.data[p.pos:], b)
	if end < 0 {
		return "", p.fail("unexpected end")
	}
	s := p.data[p.pos : p.pos+end]
	p.pos += end + 1
	return s, nil
}

func (p *phpParser) expect(s string) error {
	if !strings.HasPrefix(p.data[p.pos:], s) {
		return p.fail("expected " + s)
	}
	p.pos += len(s)
	return nil
}

func (p *phpParser) fail(msg string) error {
	return fmt.Errorf("classic: can't unserialize the job at offset %d: %s", p.pos, msg)
}

// propertyName drops the "\0*\0" (protected) or "\0Class\0" (private) prefix
// PHP puts on property names.
func propertyName(name string) string {
	if strings.HasPrefix(name, "\x00") {
		if i := strings.IndexByte(name[1:], 0); i >= 0 {
			return name[i+2:]
		}
	}
	return name
}
