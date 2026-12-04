package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ParseJSONValue preserves number tokens and reports whether a member name was cut at NUL.
func ParseJSONValue(data []byte) (any, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	renamed := false
	value, err := readJSONValue(decoder, 0, &renamed)
	if err != nil {
		return nil, false, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false, errors.New("expected a single JSON value")
	}
	return value, renamed, nil
}

func readJSONValue(decoder *json.Decoder, depth int, renamed *bool) (any, error) {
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
			name, _, cut := strings.Cut(member, "\x00")
			if cut {
				*renamed = true
			}
			if _, exists := object[name]; exists {
				return nil, fmt.Errorf("duplicate JSON member %q", name)
			}
			object[name], err = readJSONValue(decoder, depth+1, renamed)
			if err != nil {
				return nil, err
			}
		}
		_, err = decoder.Token()
		return object, err
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			item, err := readJSONValue(decoder, depth+1, renamed)
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		_, err = decoder.Token()
		return array, err
	default:
		return token, nil
	}
}
