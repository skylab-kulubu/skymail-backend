// Package strictjson decodes the small objects whose contents can
// authorize irreversible work. Every key is case-sensitive and unique.
package strictjson

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
)

// Object accepts exactly one JSON object and the listed fields.
// Missing required fields, unknown fields and trailing input fail closed.
func Object(raw []byte, required []string, optional ...string) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, len(required))
	for d.More() {
		t, err := d.Token()
		k, ok := t.(string)
		if err != nil || !ok || fields[k] != nil || (!slices.Contains(required, k) && !slices.Contains(optional, k)) {
			return nil, false
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, false
		}
		fields[k] = v
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false
	}
	for _, k := range required {
		if fields[k] == nil {
			return nil, false
		}
	}
	return fields, true
}
