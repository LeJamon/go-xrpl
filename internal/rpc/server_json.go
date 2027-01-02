//go:build !go1.27 || !goexperiment.jsonv2

package rpc

import (
	"encoding/json"
	"io"
)

func writeJSONRPCBody(w io.Writer, response any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(response); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\r\n")
	return err
}
