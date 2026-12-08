package datalog

// JSON.parse with JavaScript's object key order, for jsonb columns: node-pg parses the text Postgres
// sends (jsonb's storage order), and a JS object then lists array-index keys ("0", "1", ...) first in
// ascending order, the other keys in the order they came.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
)

// jsObject is a parsed JSON object with its keys in Object.entries order.
type jsObject struct {
	keys []string
	m    map[string]any
}

func isArrayIndex(k string) bool {
	if k == "" || (len(k) > 1 && k[0] == '0') {
		return false
	}
	n, err := strconv.ParseUint(k, 10, 64)
	return err == nil && n < 1<<32-1
}

// parseJS decodes JSON text: objects become *jsObject, arrays []any, numbers float64.
func parseJS(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return decodeJS(dec)
}

func decodeJS(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := &jsObject{m: map[string]any{}}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, _ := kt.(string)
				v, err := decodeJS(dec)
				if err != nil {
					return nil, err
				}
				if _, ok := o.m[k]; !ok {
					o.keys = append(o.keys, k)
				}
				o.m[k] = v
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			var idx, rest []string
			for _, k := range o.keys {
				if isArrayIndex(k) {
					idx = append(idx, k)
				} else {
					rest = append(rest, k)
				}
			}
			sort.Slice(idx, func(i, j int) bool {
				a, _ := strconv.ParseUint(idx[i], 10, 64)
				b, _ := strconv.ParseUint(idx[j], 10, 64)
				return a < b
			})
			o.keys = append(idx, rest...)
			return o, nil
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := decodeJS(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return arr, nil
		}
		return nil, fmt.Errorf("unexpected %v", t)
	case json.Number:
		f, _ := strconv.ParseFloat(t.String(), 64) // out of range: ±Infinity, as JS
		return f, nil
	default:
		return t, nil // string, bool, nil
	}
}
