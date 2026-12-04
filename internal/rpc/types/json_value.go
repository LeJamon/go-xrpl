package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// JSONValueNonEmpty follows JsonCpp's operator bool. Numbers and booleans are always nonempty.
func JSONValueNonEmpty(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case string:
		return value != "" && value[0] != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	}
	return true
}

// ParseJSONValue preserves number tokens and reports whether a name or value was cut at NUL.
func ParseJSONValue(data []byte) (any, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	truncated := false
	value, err := readJSONValue(decoder, 0, &truncated)
	if err != nil {
		return nil, false, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false, errors.New("expected a single JSON value")
	}
	return value, truncated, nil
}

func jsonStringPrefix(value string, truncated *bool) string {
	prefix, _, cut := strings.Cut(value, "\x00")
	if cut {
		*truncated = true
	}
	return prefix
}

func readJSONValue(decoder *json.Decoder, depth int, truncated *bool) (any, error) {
	if depth > 25 {
		return nil, errors.New("maximum JSON nesting depth exceeded")
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			member, ok := key.(string)
			if !ok {
				return nil, errors.New("expected a JSON member name")
			}
			name := jsonStringPrefix(member, truncated)
			if _, exists := object[name]; exists {
				return nil, fmt.Errorf("duplicate JSON member %q", name)
			}
			object[name], err = readJSONValue(decoder, depth+1, truncated)
			if err != nil {
				return nil, err
			}
		}
		_, err = decoder.Token()
		return object, err
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			item, err := readJSONValue(decoder, depth+1, truncated)
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		_, err = decoder.Token()
		return array, err
	default:
		if value, ok := token.(string); ok {
			return jsonStringPrefix(value, truncated), nil
		}
		return token, nil
	}
}
