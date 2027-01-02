package tx

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/stretchr/testify/require"
)

func TestMemoSizeIncludesExtraMembers(t *testing.T) {
	fields := baseCommon("AccountSet")
	memo := map[string]any{"MemoData": strings.Repeat("AB", 1018)}
	fields["Memos"] = []any{map[string]any{"Memo": memo}}
	require.Empty(t, TransactionMapLocalChecksFailureReason(TypeAccountSet, fields))
	memo["Sequence"] = uint32(1)
	tr, err := ParseFromFields(fields)
	require.NoError(t, err)
	delete(memo, "Sequence")
	require.Equal(t, "The memo exceeds the maximum allowed size.", TransactionLocalChecksFailureReason(tr))
}

func TestMemoMembersPreserveSignedFields(t *testing.T) {
	fields := baseCommon("AccountSet")
	fields["SigningPubKey"] = "ED0000000000000000000000000000000000000000000000000000000000000001"
	memo := map[string]any{"MemoData": "746963", "MemoFormat": "746163", "MemoType": "746F65", "Flags": uint32(13)}
	fields["Memos"] = []any{
		map[string]any{"Memo": map[string]any{"MemoData": ""}},
		map[string]any{"Memo": memo},
	}
	raw := encodeTx(t, fields)
	encoded, err := json.Marshal(fields)
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		parse func([]byte) (Transaction, error)
		data  []byte
	}{
		{"binary", ParseFromBinary, raw},
		{"json", ParseJSON, encoded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, err := tc.parse(tc.data)
			require.NoError(t, err)
			require.True(t, ArrayElementsValid(tr))
			got, err := serializeCurrentTransaction(tr)
			require.NoError(t, err)
			require.Equal(t, raw, got)
			rendered, err := ToJSON(tr)
			require.NoError(t, err)
			require.JSONEq(t, string(encoded), string(rendered))
			require.Equal(t, "A memo may contain only MemoType, MemoData or MemoFormat fields.", TransactionLocalChecksFailureReason(tr))

			require.NoError(t, BindRawBytes(tr, raw))
			matches, err := CurrentFieldsMatchRaw(tr)
			require.NoError(t, err)
			require.True(t, matches)
			tr.GetCommon().Memos[1].Memo.MemoData = "AB"
			matches, err = CurrentFieldsMatchRaw(tr)
			require.NoError(t, err)
			require.False(t, matches)
			got, err = serializeCurrentTransaction(tr)
			require.NoError(t, err)
			decoded, err := binarycodec.DecodeBytes(got)
			require.NoError(t, err)
			edited := decoded["Memos"].([]any)[1].(map[string]any)["Memo"].(map[string]any)
			require.Equal(t, "AB", edited["MemoData"])
			require.NotContains(t, edited, "Flags")
		})
	}
}
