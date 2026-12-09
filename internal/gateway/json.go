package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"unicode/utf8"

	"github.com/k18labs/nucleus/internal/database"
)

// Object rejects duplicate and unknown property names before decoding values.
// An empty allowed list accepts arbitrary keys (the record's schema owns them).
func Object(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, database.ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return nil, database.ErrInvalid
	}
	result := make(map[string]json.RawMessage)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return nil, database.ErrInvalid
		}
		if _, exists := result[name]; exists {
			return nil, database.ErrInvalid
		}
		if len(allowed) != 0 && !slices.Contains(allowed, name) {
			return nil, database.ErrInvalid
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, database.ErrInvalid
		}
		result[name] = value
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') {
		return nil, database.ErrInvalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, database.ErrInvalid
	}
	return result, nil
}
