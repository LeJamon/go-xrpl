package rpc

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/LeJamon/go-xrpl/internal/xrpljson"
)

const maxRPCJSONDepth = xrpljson.MaxDepth

type jsonReal = xrpljson.Real

type rpcJSONDocument struct {
	raw   []byte
	value any
}

func rpcJSONDiagnostic(err error) string {
	var parseErr *xrpljson.ParseError
	if errors.As(err, &parseErr) {
		return unableToParseRequest + parseErr.Diagnostic()
	}
	return unableToParseRequest
}

func parseRPCDocument(data []byte) (rpcJSONDocument, error) {
	doc, err := xrpljson.Reader{StrictSurrogates: true}.Parse(data)
	return rpcJSONDocument{raw: doc.Raw, value: doc.Value}, err
}

func decodeJSONUseNumber(data []byte, target any) error {
	document, err := parseRPCDocument(data)
	if err != nil {
		return err
	}
	switch out := target.(type) {
	case *map[string]any:
		if document.value == nil {
			*out = nil
			return nil
		}
		object, ok := document.value.(map[string]any)
		if ok {
			*out = object
			return nil
		}
	case *any:
		*out = document.value
		return nil
	}

	decoder := json.NewDecoder(bytes.NewReader(document.raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}
