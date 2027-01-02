package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteJSONRPCBody(t *testing.T) {
	for _, response := range []any{
		map[string]any{"result": map[string]any{"status": "success", "state": []any{}}},
		[]any{map[string]any{"id": json.Number("9007199254740993"), "value": "<a>&\u2028\u2029\xff"}, nil, []byte{0, 1}},
		map[string]any{"transactions": []any{json.RawMessage(`{"a":1, "b":null}`), strings.Repeat("AB", 600_000)}},
	} {
		var want, got bytes.Buffer
		enc := json.NewEncoder(&want)
		enc.SetEscapeHTML(false)
		require.NoError(t, enc.Encode(response))
		want.WriteString("\r\n")
		require.NoError(t, writeJSONRPCBody(&got, response))
		require.Equal(t, want.Bytes(), got.Bytes())
	}
}

func TestWriteJSONRPCBodyErrors(t *testing.T) {
	var got bytes.Buffer
	require.Error(t, writeJSONRPCBody(&got, []any{strings.Repeat("a", 8192), make(chan int)}))
	require.Empty(t, got.Bytes())

	err := errors.New("write failed")
	w := &failedResponseWriter{err: err}
	require.ErrorIs(t, writeJSONRPCBody(w, "unwritten"), err)
	require.NoError(t, writeJSONRPCBody(&got, "next"))
	require.Equal(t, "\"next\"\n\r\n", got.String())
}

type failedResponseWriter struct{ err error }

func (w *failedResponseWriter) Write([]byte) (int, error) { return 0, w.err }

func BenchmarkWriteJSONRPCPage(b *testing.B) {
	rows := make([]map[string]any, 200)
	for i := range rows {
		rows[i] = map[string]any{"ledger_index": i, "tx_blob": strings.Repeat("AB", 256), "meta": strings.Repeat("CD", 512), "validated": true}
	}
	page := map[string]any{"result": map[string]any{"status": "success", "transactions": rows}}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := writeJSONRPCBody(io.Discard, page); err != nil {
				b.Error(err)
			}
		}
	})
}
