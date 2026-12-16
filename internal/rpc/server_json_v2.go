//go:build go1.27 && goexperiment.jsonv2

package rpc

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"sync"
)

// Keep large response buffers separate from the small encodes done while
// parsing requests. A failed marshal must not write a partial HTTP response.
var responseBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func writeJSONRPCBody(w io.Writer, response any) error {
	buf := responseBuffers.Get().(*bytes.Buffer)
	defer func() {
		if buf.Cap() <= 1<<20 {
			buf.Reset()
			responseBuffers.Put(buf)
		}
	}()

	if err := jsonv2.MarshalWrite(buf, response, json.DefaultOptionsV1(), jsontext.EscapeForHTML(false)); err != nil {
		return err
	}
	buf.WriteString("\n\r\n")
	_, err := buf.WriteTo(w)
	return err
}
