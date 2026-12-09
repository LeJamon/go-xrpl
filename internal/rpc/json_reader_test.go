package rpc

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRPCDocumentRejectsDuplicateMembersRecursively(t *testing.T) {
	for _, document := range []string{
		`{"method":"ping","method":"other"}`,
		`{"nested":{"value":1,"value":2}}`,
		`{"nested":[{"value":1,"value":2}]}`,
		`{"a\u0000ignored":1,"a":2}`,
		`{"\u0061":1,"a":2}`,
	} {
		t.Run(document, func(t *testing.T) {
			_, err := parseRPCDocument([]byte(document))
			require.Error(t, err)
		})
	}
}

func TestRPCDocumentCanonicalizesCommentsAndUsesFirstRoot(t *testing.T) {
	document := []byte(`/* leading */ { "method" : "ping", /* member */ "params" : [ /* value */ {} ] } {"ignored":true}`)

	parsed, err := parseRPCDocument(document)
	require.NoError(t, err)
	require.Equal(t, `{"method":"ping","params":[{}]}`, string(parsed.raw))
	require.Equal(t, map[string]any{
		"method": "ping",
		"params": []any{map[string]any{}},
	}, parsed.value)
}

func TestHTTPParserUsesFirstRootAndRejectsDuplicateMembers(t *testing.T) {
	server := newTransportRegressionServer(t)

	trailing := postTransportRegressionRequest(t, server, `{"method":"ping","params":[{}]}{"method":"ignored"}`)
	require.Equal(t, http.StatusOK, trailing.Code)

	duplicate := postTransportRegressionRequest(t, server, `{"method":"ping","params":[{"nested":{"value":1,"value":2}}]}`)
	require.Equal(t, http.StatusBadRequest, duplicate.Code)
	require.Contains(t, duplicate.Body.String(), unableToParseRequest+"* Line 1, Column 49\n  Key 'value' appears twice.\n")
}

func TestRPCDocumentPreservesRealNumberToken(t *testing.T) {
	parsed, err := parseRPCDocument([]byte(`{"real":0.0}`))
	require.NoError(t, err)
	require.Equal(t, `{"real":0.0}`, string(parsed.raw))

	var value any
	require.NoError(t, decodeJSONUseNumber(parsed.raw, &value))
	require.Equal(t, map[string]any{"real": jsonReal(0)}, value)
}

func TestRPCDocumentStringStorageAndEmptyMember(t *testing.T) {
	document, err := parseRPCDocument([]byte(`{"label":"before\u0000after","empty":{"":1,}}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"label":"before","empty":{"":1}}`, string(document.raw))
	require.Equal(t, "before", document.value.(map[string]any)["label"])

	_, err = parseRPCDocument([]byte(`{"label":1,}`))
	require.Error(t, err)
}

func TestRPCDocumentRejectsInvalidSecondSurrogate(t *testing.T) {
	_, err := parseRPCDocument([]byte(`{"id":"\uD83D\u0041"}`))
	require.ErrorContains(t, err, "low surrogate expected")
}

func TestRPCDocumentDepthLimitMatchesTransport(t *testing.T) {
	_, err := parseRPCDocument([]byte(nestedJSONObject(maxRPCJSONDepth + 1)))
	require.Error(t, err)
}
