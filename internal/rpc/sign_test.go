package rpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func signingEnabledContext(ctx *types.RpcContext) *types.RpcContext {
	clone := *ctx
	clone.Services = types.NewTestServiceGraphFrom(ctx.Services, func(services *types.ServiceContainer) {
		services.Capabilities.SigningEnabled = true
	})
	return &clone
}

// WalletPropose Tests

func TestWalletPropose_RandomGeneration(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// Generate wallet with no parameters (random seed)
	result, err := handler.Handle(ctx, nil)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)

	// Verify all required fields are present
	assert.Contains(t, resultMap, "account_id")
	assert.Contains(t, resultMap, "key_type")
	assert.Contains(t, resultMap, "master_seed")
	assert.Contains(t, resultMap, "master_seed_hex")
	assert.Contains(t, resultMap, "public_key")
	assert.Contains(t, resultMap, "public_key_hex")

	// Default key type should be secp256k1
	assert.Equal(t, "secp256k1", resultMap["key_type"])

	// Account ID should start with 'r'
	accountID := resultMap["account_id"].(string)
	assert.True(t, len(accountID) > 0 && accountID[0] == 'r')

	// Master seed should start with 's'
	masterSeed := resultMap["master_seed"].(string)
	assert.True(t, len(masterSeed) > 0 && masterSeed[0] == 's')
}

func TestWalletPropose_RandomGenerationEd25519(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{"key_type": "ed25519"}`)
	result, err := handler.Handle(ctx, params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	assert.Equal(t, "ed25519", resultMap["key_type"])

	// ED25519 public keys start with "ED"
	publicKeyHex := resultMap["public_key_hex"].(string)
	assert.True(t, len(publicKeyHex) >= 2 && publicKeyHex[:2] == "ED")
}

func TestWalletPropose_FromPassphrase(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// Using the well-known masterpassphrase
	params := json.RawMessage(`{"passphrase": "masterpassphrase"}`)
	result, err := handler.Handle(ctx, params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)

	// Should have a warning about passphrase
	assert.Contains(t, resultMap, "warning")
	warning := resultMap["warning"].(string)
	assert.Contains(t, warning, "passphrase")

	// Verify deterministic derivation - running twice should give same result
	result2, err2 := handler.Handle(ctx, params)
	require.Nil(t, err2)
	resultMap2 := result2.(map[string]any)

	assert.Equal(t, resultMap["account_id"], resultMap2["account_id"])
	assert.Equal(t, resultMap["public_key_hex"], resultMap2["public_key_hex"])
}

func TestWalletPropose_FromPassphraseEd25519(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"passphrase": "masterpassphrase",
		"key_type": "ed25519"
	}`)
	result, err := handler.Handle(ctx, params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	assert.Equal(t, "ed25519", resultMap["key_type"])
	assert.Contains(t, resultMap, "warning")
}

func TestWalletPropose_FromSeed(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// Valid secp256k1 seed
	params := json.RawMessage(`{"seed": "sn3nxiW7v8KXzPzAqzyHXbSSKNuN9"}`)
	result, err := handler.Handle(ctx, params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	assert.Contains(t, resultMap, "account_id")
	assert.Equal(t, "secp256k1", resultMap["key_type"])

	// No warning for seed-based derivation
	_, hasWarning := resultMap["warning"]
	assert.False(t, hasWarning)
}

func TestWalletPropose_FromSeedHex(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// 16-byte hex seed
	params := json.RawMessage(`{"seed_hex": "DEDCE9CE67B451D852FD4E846FCDE31C"}`)
	result, err := handler.Handle(ctx, params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	assert.Contains(t, resultMap, "account_id")
}

func TestWalletPropose_InvalidKeyType(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{"key_type": "invalid"}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Equal(t, "invalidParams", err.ErrorString)
	assert.Equal(t, "Invalid parameters.", err.Message)
}

func TestWalletPropose_InvalidSeed(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{"seed": "invalid_seed"}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcBAD_SEED, err.Code)
	assert.Equal(t, "badSeed", err.ErrorString)
}

func TestWalletPropose_InvalidSeedHex(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// Invalid hex (not 16 bytes)
	params := json.RawMessage(`{"seed_hex": "DEADBEEF"}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcBAD_SEED, err.Code)
}

func TestWalletPropose_SeedKeyTypeMismatch(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// Ed25519 seed with secp256k1 key_type should fail
	// The seed sEdTM1uX8pu2do5XvTnutH6HsouMn is an ed25519 seed
	params := json.RawMessage(`{
		"seed": "sEdTM1uX8pu2do5XvTnutH6HsouMn",
		"key_type": "secp256k1"
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcBAD_SEED, err.Code)
}

func TestWalletPropose_LowEntropyPassphrase(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// Short passphrase should have low entropy warning
	params := json.RawMessage(`{"passphrase": "abc"}`)
	result, err := handler.Handle(ctx, params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	warning := resultMap["warning"].(string)
	assert.Contains(t, warning, "low entropy")
}

func TestWalletPropose_Metadata(t *testing.T) {
	handler := &handlers.WalletProposeMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		// rippled: Role::ADMIN (Handler.cpp line 192)
		assert.Equal(t, types.RoleAdmin, handler.RequiredRole())
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := handler.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

func TestWalletPropose_SeedResolution(t *testing.T) {
	const (
		aliceAccount = "rpUVSDF5SLDWfw67yPEx16eU7p7UHmDSCp"
		aliceSeed    = "shEonzD7pxzzjWbWBWD9jRfk1QJYu"
		aliceEdSeed  = "sEdTi8ntuTcRaJnYLjaCV4CAeURcHVD"
		aliceEdAcct  = "rwSSkb6d767oywc87bYSeHhpzmUhwQRRdm"
		lowEntropy   = "This wallet was generated using a user-supplied passphrase that has low entropy and is vulnerable to brute-force attacks."
		highEntropy  = "This wallet was generated using a user-supplied passphrase. It may be vulnerable to brute-force attacks."
	)

	tests := []struct {
		name       string
		params     string
		account    string
		keyType    string
		masterSeed string
		warning    string
	}{
		{name: "passphrase holding a base58 seed", params: `{"passphrase":"` + aliceSeed + `"}`, account: aliceAccount, keyType: "secp256k1", masterSeed: aliceSeed},
		{name: "passphrase holding a hex seed", params: `{"passphrase":"00000000000000000000000000000000"}`, account: "rGCkuB7PBr5tNy68tPEABEtcdno4hE6Y7f", keyType: "secp256k1", masterSeed: "sp6JS7f14BuwFY8Mw6bTtLKWauoUs"},
		{name: "passphrase holding RFC 1751 words", params: `{"passphrase":"MAD BODY ACE MINT OKAY HUB WHAT DATA SACK FLAT DANA MATH"}`, account: "rhcfR9Cg98qCxHpCcPBmMonbDBXo84wyTn", keyType: "secp256k1", masterSeed: "shHM53KPZ87Gwdqarm1bAmPeXg8Tn"},
		{name: "seed in xrpl.js Ed25519 encoding", params: `{"seed":"` + aliceEdSeed + `"}`, account: aliceEdAcct, keyType: "ed25519", masterSeed: aliceSeed},
		{name: "passphrase in xrpl.js Ed25519 encoding", params: `{"passphrase":"` + aliceEdSeed + `"}`, account: aliceEdAcct, keyType: "ed25519", masterSeed: aliceSeed},
		{name: "Ed25519 seed takes precedence over seed_hex", params: `{"seed":"` + aliceEdSeed + `","seed_hex":"zz"}`, account: aliceEdAcct, keyType: "ed25519", masterSeed: aliceSeed},
		{name: "Ed25519 wallet reports a family seed", params: `{"key_type":"ed25519","passphrase":"masterpassphrase"}`, account: "rGWrZyQqhTp9Xu7G5Pkayo7bXjH4k4QYpf", keyType: "ed25519", masterSeed: "snoPBrXtMeMyMHUVTgbuqAfg1SUTb", warning: lowEntropy},
		{name: "entropy counts bytes", params: `{"passphrase":"日本語のパスフレーズ"}`, account: "rBVC5wLP2gzskAkRDJNHAmd8ZfPijedpD8", keyType: "secp256k1", masterSeed: "ssbxRUF8kALUVyQ6XAUnpNBXomEeR", warning: highEntropy},
		{name: "passphrase of 0 is the zero seed", params: `{"passphrase":"0"}`, account: "rGCkuB7PBr5tNy68tPEABEtcdno4hE6Y7f", keyType: "secp256k1", masterSeed: "sp6JS7f14BuwFY8Mw6bTtLKWauoUs", warning: lowEntropy},
		{name: "seed_hex of 0 is the zero seed", params: `{"seed_hex":"0"}`, account: "rGCkuB7PBr5tNy68tPEABEtcdno4hE6Y7f", keyType: "secp256k1", masterSeed: "sp6JS7f14BuwFY8Mw6bTtLKWauoUs"},
		{name: "Ed25519 seed_hex of 0", params: `{"seed_hex":"0","key_type":"ed25519"}`, account: "r9zRhGr7b6xPekLvT6wP4qNdWMryaumZS7", keyType: "ed25519", masterSeed: "sp6JS7f14BuwFY8Mw6bTtLKWauoUs"},
		{name: "node public token with a bad key type byte is a passphrase", params: `{"passphrase":"n9Q4jQEShZ8NRw7RrexfHeEdqkULxyfZAJerUATaN44xFj8kFvfV"}`, account: "rUWvbmF4QDxf3YP65kzwmgRdoBcY1qbgbn", keyType: "secp256k1", masterSeed: "ssPDkUiFQCK1fAi13D6AE3JBgbMZU", warning: highEntropy},
		{name: "account token with 21 bytes is a passphrase", params: `{"passphrase":"rrrrrrrrrrrrrrrrrrrrrra5oA2D"}`, account: "rnUhcfhUyk9AWExXx7T4ujev3YvrBPTTrJ", keyType: "secp256k1", masterSeed: "ssxhxds6xAcFNSvYAWWq8Q5n4qW2p", warning: lowEntropy},
		{name: "node private token with 31 bytes is a passphrase", params: `{"passphrase":"EaVqCfJH8V5GfEMHPPKsTYQic3sWx3cRC2meqTRvpm8ViZArZ"}`, account: "r4bPFZBAb4ZorCyeYAHbxocpaAqiDiPMtQ", keyType: "secp256k1", masterSeed: "snwXSuar8Z8zkTQuK6RnQ3v1dWSkJ", warning: highEntropy},
		{name: "passphrase cut at NUL", params: `{"passphrase":"0\u0000x"}`, account: "rGCkuB7PBr5tNy68tPEABEtcdno4hE6Y7f", keyType: "secp256k1", masterSeed: "sp6JS7f14BuwFY8Mw6bTtLKWauoUs", warning: lowEntropy},
		{name: "seed cut at NUL", params: `{"seed":"` + aliceSeed + `\u0000x"}`, account: aliceAccount, keyType: "secp256k1", masterSeed: aliceSeed},
		{name: "seed_hex cut at NUL", params: `{"seed_hex":"0\u0000zz"}`, account: "rGCkuB7PBr5tNy68tPEABEtcdno4hE6Y7f", keyType: "secp256k1", masterSeed: "sp6JS7f14BuwFY8Mw6bTtLKWauoUs"},
		{name: "Ed25519 passphrase cut at NUL", params: `{"passphrase":"` + aliceEdSeed + `\u0000x"}`, account: aliceEdAcct, keyType: "ed25519", masterSeed: aliceSeed},
		{name: "Ed25519 seed cut at NUL", params: `{"seed":"` + aliceEdSeed + `\u0000x"}`, account: aliceEdAcct, keyType: "ed25519", masterSeed: aliceSeed},
		{name: "key_type cut at NUL", params: `{"key_type":"ed25519\u0000x","seed_hex":"0"}`, account: "r9zRhGr7b6xPekLvT6wP4qNdWMryaumZS7", keyType: "ed25519", masterSeed: "sp6JS7f14BuwFY8Mw6bTtLKWauoUs"},
		{name: "warning reads the passphrase cut at NUL", params: `{"passphrase":"a\u0000Zq8#vP2!mK9@xL4$wR7^tN1&yB6*cJ3"}`, account: "rnUy2SHTrB9DubsPmkJZUXTf5FcNDGrYEA", keyType: "secp256k1", masterSeed: "ss3ZBtHP76JCkoQAt6Pq9hyGE4Kuf", warning: lowEntropy},
	}

	handler := &handlers.WalletProposeMethod{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, rpcErr := handler.Handle(&types.RpcContext{ApiVersion: types.ApiVersion1}, json.RawMessage(tc.params))
			require.Nil(t, rpcErr)
			resultMap := result.(map[string]any)
			assert.Equal(t, tc.account, resultMap["account_id"])
			assert.Equal(t, tc.keyType, resultMap["key_type"])
			assert.Equal(t, tc.masterSeed, resultMap["master_seed"])
			if tc.warning == "" {
				assert.NotContains(t, resultMap, "warning")
			} else {
				assert.Equal(t, tc.warning, resultMap["warning"])
			}
		})
	}
}

func TestWalletPropose_PassphraseWhitespace(t *testing.T) {
	const phrase = "MAD BODY ACE MINT OKAY HUB WHAT DATA SACK FLAT DANA MATH"
	tests := []struct {
		name       string
		passphrase string
		seedHex    string
		account    string
	}{
		{
			name:       "ASCII whitespace",
			passphrase: "\t\n" + strings.ReplaceAll(phrase, " ", " \t\r\n\v\f") + "\r\n",
			seedHex:    "71ED064155FFADFA38782C5E0158CB26",
			account:    "rhcfR9Cg98qCxHpCcPBmMonbDBXo84wyTn",
		},
		{
			name:       "nonbreaking separators",
			passphrase: strings.ReplaceAll(phrase, " ", "\u00a0"),
			seedHex:    "F12FE7EC3CBC28E029080A892823DAC4",
			account:    "rG5oq9gDT9HJj5fZXpZ2UXPRLTbvqEqSQ4",
		},
		{
			name:       "nonbreaking prefix",
			passphrase: "\u00a0" + phrase,
			seedHex:    "B8158A3517D9ADC3480D543489419BF9",
			account:    "rhfBmNS8zZaZzso422chkZsSFaLdW6fktL",
		},
		{
			name:       "nonbreaking suffix",
			passphrase: phrase + "\u00a0",
			seedHex:    "DD33F1F6A003A1FB12D4C9E6D0707049",
			account:    "rhp1oe8VS7MfJgRAYDAS3kcCE9RoAnkira",
		},
		{
			name:       "em space separators",
			passphrase: strings.ReplaceAll(phrase, " ", "\u2003"),
			seedHex:    "D9C806380C2F3A6AB011C2B096775321",
			account:    "r9K3izv4ojKRxfgbdwp7apE1jyRK5oD5qv",
		},
	}

	handler := &handlers.WalletProposeMethod{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params, err := json.Marshal(map[string]string{"passphrase": tc.passphrase})
			require.NoError(t, err)
			result, rpcErr := handler.Handle(&types.RpcContext{ApiVersion: types.ApiVersion1}, params)
			require.Nil(t, rpcErr)
			resultMap := result.(map[string]any)
			assert.Equal(t, tc.seedHex, resultMap["master_seed_hex"])
			assert.Equal(t, tc.account, resultMap["account_id"])
			assert.Equal(t, "secp256k1", resultMap["key_type"])
			assert.Equal(t, "This wallet was generated using a user-supplied passphrase. It may be vulnerable to brute-force attacks.", resultMap["warning"])
		})
	}
}

func TestWalletPropose_SeedErrors(t *testing.T) {
	const exactlyOne = "Exactly one of the following must be specified: passphrase, seed or seed_hex"

	tests := []struct {
		name    string
		params  string
		code    int
		message string
	}{
		{name: "empty passphrase", params: `{"passphrase":""}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "empty seed", params: `{"seed":""}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "empty seed_hex", params: `{"seed_hex":""}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "passphrase holding an account", params: `{"passphrase":"rpUVSDF5SLDWfw67yPEx16eU7p7UHmDSCp"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "passphrase holding a node public key", params: `{"passphrase":"n9JYAWtvksy4DZSeCSzB8t1o4z9ovKCQt33FVVUtWYWYv3SbwZCR"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "passphrase holding an account secret key", params: `{"passphrase":"p9akeNa1rAwBPKjkLVs7YVMU3BEXQcpLA9SG2JESx4qSekgvWHE"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "seed_hex shorter than 128 bits", params: `{"seed_hex":"00"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "Ed25519 seed with secp256k1 key type", params: `{"seed":"sEdTi8ntuTcRaJnYLjaCV4CAeURcHVD","key_type":"secp256k1"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "seed and passphrase", params: `{"seed":"shEonzD7pxzzjWbWBWD9jRfk1QJYu","passphrase":"x"}`, code: rpcerrors.RpcINVALID_PARAMS, message: exactlyOne},
		{name: "passphrase checked before an Ed25519 seed", params: `{"passphrase":"x","seed":"sEdTi8ntuTcRaJnYLjaCV4CAeURcHVD"}`, code: rpcerrors.RpcINVALID_PARAMS, message: exactlyOne},
		{name: "seed_hex and passphrase", params: `{"seed_hex":"00000000000000000000000000000000","passphrase":"x"}`, code: rpcerrors.RpcINVALID_PARAMS, message: exactlyOne},
		{name: "non-string seed", params: `{"seed":5}`, code: rpcerrors.RpcINVALID_PARAMS, message: "Invalid field 'seed', not string."},
		{name: "non-string passphrase", params: `{"passphrase":5}`, code: rpcerrors.RpcINVALID_PARAMS, message: "Invalid field 'passphrase', not string."},
		{name: "non-string key type", params: `{"key_type":5}`, code: rpcerrors.RpcINVALID_PARAMS, message: "Invalid field 'key_type', not string."},
		{name: "key type is case sensitive", params: `{"key_type":"ED25519","passphrase":"x"}`, code: rpcerrors.RpcINVALID_PARAMS, message: "Invalid parameters."},
		{name: "passphrase starting with NUL", params: `{"passphrase":"\u0000abc"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "seed starting with NUL", params: `{"seed":"\u0000shEonzD7pxzzjWbWBWD9jRfk1QJYu"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "seed_hex of a NUL", params: `{"seed_hex":"\u0000"}`, code: rpcerrors.RpcBAD_SEED, message: "Disallowed seed."},
		{name: "key type starting with NUL", params: `{"key_type":"\u0000ed25519","seed_hex":"0"}`, code: rpcerrors.RpcINVALID_PARAMS, message: "Invalid parameters."},
	}

	handler := &handlers.WalletProposeMethod{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, rpcErr := handler.Handle(&types.RpcContext{ApiVersion: types.ApiVersion1}, json.RawMessage(tc.params))
			require.NotNil(t, rpcErr)
			assert.Equal(t, tc.code, rpcErr.Code)
			assert.Equal(t, tc.message, rpcErr.Message)
		})
	}
}

// Sign Tests

func TestSign_MissingTxJson(t *testing.T) {
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	for _, tc := range []struct {
		params  string
		message string
	}{
		{params: `{"secret": "sn3nxiW7v8KXzPzAqzyHXbSSKNuN9"}`, message: "Missing field 'tx_json'."},
		{params: `{"secret": "not a seed"}`, message: "Missing field 'tx_json'."},
		{params: `{}`, message: "Missing field 'secret'."},
	} {
		t.Run(tc.params, func(t *testing.T) {
			_, err := handler.Handle(signingEnabledContext(ctx), json.RawMessage(tc.params))
			require.NotNil(t, err)
			assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
			assert.Equal(t, tc.message, err.Message)
		})
	}
}

func TestSign_MissingCredentials(t *testing.T) {
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		}
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "Missing field 'secret'.")
}

func TestSign_CredentialFieldPresence(t *testing.T) {
	handler := &handlers.SignMethod{}

	tests := []struct {
		name        string
		apiVersion  int
		credentials string
		code        int
		message     string
	}{
		{
			name:        "empty secret is still selected",
			apiVersion:  types.ApiVersion1,
			credentials: `"secret":""`,
			code:        rpcerrors.RpcBAD_SEED,
			message:     "Invalid field 'secret'.",
		},
		{
			name:        "empty secret counts alongside seed",
			apiVersion:  types.ApiVersion1,
			credentials: `"secret":"","seed":"snoPBrXtMeMyMHUVTgbuqAfg1SUTb"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Exactly one of the following must be specified: passphrase, secret, seed or seed_hex",
		},
		{
			name:        "empty key type is present",
			apiVersion:  types.ApiVersion2,
			credentials: `"seed":"snoPBrXtMeMyMHUVTgbuqAfg1SUTb","key_type":""`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'key_type'.",
		},
		{
			name:        "key type must be a string",
			apiVersion:  types.ApiVersion1,
			credentials: `"seed":"snoPBrXtMeMyMHUVTgbuqAfg1SUTb","key_type":null`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'key_type', not string.",
		},
		{
			name:        "key type is case sensitive",
			apiVersion:  types.ApiVersion2,
			credentials: `"seed":"snoPBrXtMeMyMHUVTgbuqAfg1SUTb","key_type":"SECP256K1"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'key_type'.",
		},
		{
			name:        "passphrase must be a string",
			apiVersion:  types.ApiVersion1,
			credentials: `"passphrase":null,"key_type":"secp256k1"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'passphrase', not string.",
		},
		{
			name:        "seed must be a string",
			apiVersion:  types.ApiVersion1,
			credentials: `"seed":1,"key_type":"secp256k1"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'seed', not string.",
		},
		{
			name:        "seed hex must be a string",
			apiVersion:  types.ApiVersion1,
			credentials: `"seed_hex":false,"key_type":"secp256k1"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'seed_hex', not string.",
		},
		{
			name:        "ordinary passphrase without key type uses legacy secret path",
			apiVersion:  types.ApiVersion1,
			credentials: `"passphrase":"masterpassphrase"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'secret', not string.",
		},
		{
			name:        "ordinary seed without key type uses legacy secret path",
			apiVersion:  types.ApiVersion1,
			credentials: `"seed":"snoPBrXtMeMyMHUVTgbuqAfg1SUTb"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'secret', not string.",
		},
		{
			name:        "ordinary seed hex without key type uses legacy secret path",
			apiVersion:  types.ApiVersion1,
			credentials: `"seed_hex":"DEDCE9CE67B451D852FD4E846FCDE31C"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'secret', not string.",
		},
		{
			name:        "seed hex shorter than 128 bits",
			apiVersion:  types.ApiVersion1,
			credentials: `"seed_hex":"00","key_type":"secp256k1"`,
			code:        rpcerrors.RpcBAD_SEED,
			message:     "Disallowed seed.",
		},
		{
			name:        "secret starting with NUL",
			apiVersion:  types.ApiVersion1,
			credentials: `"secret":"\u0000abc"`,
			code:        rpcerrors.RpcBAD_SEED,
			message:     "Invalid field 'secret'.",
		},
		{
			name:        "passphrase starting with NUL",
			apiVersion:  types.ApiVersion1,
			credentials: `"passphrase":"\u0000abc","key_type":"secp256k1"`,
			code:        rpcerrors.RpcBAD_SEED,
			message:     "Disallowed seed.",
		},
		{
			name:        "key_type starting with NUL",
			apiVersion:  types.ApiVersion1,
			credentials: `"seed_hex":"0","key_type":"\u0000ed25519"`,
			code:        rpcerrors.RpcINVALID_PARAMS,
			message:     "Invalid field 'key_type'.",
		},
		{
			name:        "ed seed rejects explicit secp key type",
			apiVersion:  types.ApiVersion2,
			credentials: `"seed":"sEdTzRkEgPoxDG1mJ6WkSucHWnMkm1H","key_type":"secp256k1"`,
			code:        rpcerrors.RpcBAD_SEED,
			message:     "Specified seed is for an Ed25519 wallet.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := json.RawMessage(`{"tx_json":{},"offline":true,` + tc.credentials + `}`)
			_, rpcErr := handler.Handle(signingEnabledContext(&types.RpcContext{ApiVersion: tc.apiVersion}), params)
			require.NotNil(t, rpcErr)
			assert.Equal(t, tc.code, rpcErr.Code)
			assert.Equal(t, tc.message, rpcErr.Message)
		})
	}
}

func TestSign_LegacySecretRejectsKeyTokens(t *testing.T) {
	for _, secret := range []string{
		"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"aBQG8RQAzjs1eTKFEAQXr2gS4utcDiEC9wmi7pfUPTi27VCahwgw",
		"n94a1u4jAz288pZLtw6yFWVbi89YamiC6JBXPVUj5zmExe5fTVg9",
		"p9JfM6HHi64m6mvB6v5k7G2b1cXzGmYiCNJf6GHPKvFTWdeRVjh",
		"pnen77YEeUd4fFKG7iycBWcwKpTaeFRkW2WFostaATy1DSupwXe",
	} {
		t.Run(secret[:1], func(t *testing.T) {
			params := json.RawMessage(`{"tx_json":{},"offline":true,"secret":"` + secret + `"}`)
			_, rpcErr := (&handlers.SignMethod{}).Handle(signingEnabledContext(&types.RpcContext{ApiVersion: types.ApiVersion1}), params)
			require.NotNil(t, rpcErr)
			assert.Equal(t, rpcerrors.RpcBAD_SEED, rpcErr.Code)
			assert.Equal(t, "Invalid field 'secret'.", rpcErr.Message)
		})
	}
}

func TestSign_ZeroSeedCredentials(t *testing.T) {
	const (
		secpAccount = "rGCkuB7PBr5tNy68tPEABEtcdno4hE6Y7f"
		secpKey     = "0390A196799EE412284A5D80BF78C3E84CBB80E1437A0AECD9ADF94D7FEAAFA284"
		edAccount   = "r9zRhGr7b6xPekLvT6wP4qNdWMryaumZS7"
		edKey       = "ED1A7C082846CFF58FF9A892BA4BA2593151CCF1DBA59F37714CC9ED39824AF85F"
	)

	tests := []struct {
		name        string
		signFor     bool
		account     string
		credentials map[string]any
		publicKey   string
	}{
		{name: "secret", account: secpAccount, credentials: map[string]any{"secret": "0"}, publicKey: secpKey},
		{name: "passphrase", account: secpAccount, credentials: map[string]any{"passphrase": "0", "key_type": "secp256k1"}, publicKey: secpKey},
		{name: "seed_hex", account: secpAccount, credentials: map[string]any{"seed_hex": "0", "key_type": "secp256k1"}, publicKey: secpKey},
		{name: "Ed25519 seed_hex", account: edAccount, credentials: map[string]any{"seed_hex": "0", "key_type": "ed25519"}, publicKey: edKey},
		{name: "sign_for secret", signFor: true, account: secpAccount, credentials: map[string]any{"secret": "0"}, publicKey: secpKey},
		{name: "secret cut at NUL", account: secpAccount, credentials: map[string]any{"secret": "0\x00x"}, publicKey: secpKey},
		{name: "passphrase cut at NUL", account: secpAccount, credentials: map[string]any{"passphrase": "0\x00x", "key_type": "secp256k1"}, publicKey: secpKey},
		{name: "seed cut at NUL", account: secpAccount, credentials: map[string]any{"seed": "sp6JS7f14BuwFY8Mw6bTtLKWauoUs\x00x", "key_type": "secp256k1"}, publicKey: secpKey},
		{name: "seed_hex cut at NUL", account: secpAccount, credentials: map[string]any{"seed_hex": "0\x00x", "key_type": "secp256k1"}, publicKey: secpKey},
		{name: "key_type cut at NUL", account: edAccount, credentials: map[string]any{"seed_hex": "0\x00x", "key_type": "ed25519\x00x"}, publicKey: edKey},
		{name: "Ed25519 secret cut at NUL", account: "rwSSkb6d767oywc87bYSeHhpzmUhwQRRdm", credentials: map[string]any{"secret": "sEdTi8ntuTcRaJnYLjaCV4CAeURcHVD\x00x"}, publicKey: "ED68C86FDDFED0909B4F7BC5477617BBEB05DAEF9C4D71C1114B30F2F85304523F"},
		{name: "sign_for secret cut at NUL", signFor: true, account: secpAccount, credentials: map[string]any{"secret": "0\x00x"}, publicKey: secpKey},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			txJSON := map[string]any{
				"TransactionType": "AccountSet",
				"Account":         tc.account,
				"Fee":             "10",
				"Sequence":        1,
			}
			params := map[string]any{"offline": true, "tx_json": txJSON}
			for key, value := range tc.credentials {
				params[key] = value
			}
			var handler types.MethodHandler = &handlers.SignMethod{}
			if tc.signFor {
				txJSON["Account"] = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
				txJSON["SigningPubKey"] = ""
				params["account"] = tc.account
				handler = &handlers.SignForMethod{}
			}
			raw, err := json.Marshal(params)
			require.NoError(t, err)

			result, rpcErr := handler.Handle(signingEnabledContext(&types.RpcContext{ApiVersion: types.ApiVersion1}), raw)
			require.Nil(t, rpcErr)
			signed := result.(map[string]any)["tx_json"].(map[string]any)
			if tc.signFor {
				signers := signed["Signers"].([]map[string]any)
				require.Len(t, signers, 1)
				signer := signers[0]["Signer"].(map[string]any)
				assert.Equal(t, tc.account, signer["Account"])
				assert.Equal(t, tc.publicKey, signer["SigningPubKey"])
				return
			}
			assert.Equal(t, tc.publicKey, signed["SigningPubKey"])
		})
	}
}

func TestSign_InvalidKeyType(t *testing.T) {
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"seed_hex": "DEDCE9CE67B451D852FD4E846FCDE31C",
		"key_type": "invalid"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	// API v1: rippled returns invalidParams for bad key_type
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
}

func TestSign_InvalidSeed(t *testing.T) {
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"secret": "invalid_seed"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	// The shared credential helper treats "invalid_seed" as a passphrase
	// (fallback after base58 and hex parsing fail), so it succeeds in
	// deriving a keypair. The error now surfaces later as invalid params
	// when the derived account doesn't match. For API v1, with the
	// legacy "secret" field, rippled falls back to passphrase too.
	assert.NotNil(t, err)
}

func TestSign_AccountMismatch(t *testing.T) {
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Account in tx_json doesn't match the key derived from seed_hex
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Destination": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Amount": "1000000"
		},
		"seed_hex": "DEDCE9CE67B451D852FD4E846FCDE31C",
		"key_type": "secp256k1"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcBAD_SECRET, err.Code)
	assert.Equal(t, "badSecret", err.ErrorString)
	assert.Equal(t, "Secret does not match account.", err.Message)
}

func TestSign_LedgerServiceUnavailable(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   nil,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"seed_hex": "DEDCE9CE67B451D852FD4E846FCDE31C",
		"key_type": "secp256k1"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINTERNAL, err.Code)
	assert.Equal(t, "Internal error.", err.Message)
}

func TestSign_OfflineMode(t *testing.T) {
	// No services needed for offline mode
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   nil,
	}

	// Use passphrase and provide all required fields
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1,
			"LastLedgerSequence": 100
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	assert.Contains(t, resultMap, "tx_blob")
	assert.Contains(t, resultMap, "tx_json")

	// Verify tx_json has TxnSignature
	txJson := resultMap["tx_json"].(map[string]any)
	assert.Contains(t, txJson, "TxnSignature")
	assert.Contains(t, txJson, "SigningPubKey")
	assert.Contains(t, txJson, "hash")
}

func TestSignValidatesSuppliedKeyBeforeReplacingIt(t *testing.T) {
	for _, target := range []string{"", "SponsorSignature"} {
		fields := map[string]any{
			"TransactionType": "AccountSet", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Fee": "10", "Sequence": 1, "SigningPubKey": "invalid",
		}
		request := map[string]any{"secret": "masterpassphrase", "offline": true, "tx_json": fields}
		path := "tx_json.SigningPubKey"
		if target != "" {
			request["signature_target"] = target
			fields["SigningPubKey"] = ""
			fields[target] = map[string]any{"SigningPubKey": "invalid"}
			path = "tx_json." + target + ".SigningPubKey"
		}
		params, err := json.Marshal(request)
		require.NoError(t, err)
		ctx := signingEnabledContext(&types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1})
		_, rpcErr := (&handlers.SignMethod{}).Handle(ctx, params)
		require.NotNil(t, rpcErr)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, rpcErr.Code)
		assert.Equal(t, "Field '"+path+"' has invalid data.", rpcErr.Message)
	}
}

func TestSignRejectsTransactionsThatCannotRoundTrip(t *testing.T) {
	const destination = "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"
	ctx := signingEnabledContext(&types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1})
	const sterilize = "Unable to sterilize transaction."
	// A path step with nothing but a zero account or issuer is empty, so the
	// local path check rejects it before the round trip (STTx.cpp:856-862,
	// TransactionSign.cpp:700-702).
	const nonCanonicalPath = "A path element is not canonical."
	for _, test := range []struct {
		name    string
		field   string
		value   any
		code    int
		message string
	}{
		{"zero issuer", "SendMax", map[string]any{"currency": "USD", "issuer": "0", "value": "1"}, rpcerrors.RpcINTERNAL, sterilize},
		{"non-native fee with zero issuer", "Fee", map[string]any{"currency": "USD", "issuer": "0", "value": "1"}, rpcerrors.RpcINTERNAL, sterilize},
		{"zero account step", "Paths", []any{[]any{map[string]any{"account": "0"}}}, rpcerrors.RpcINVALID_PARAMS, nonCanonicalPath},
		{"zero issuer after currency step", "Paths", []any{[]any{map[string]any{"currency": "USD"}, map[string]any{"issuer": "0"}}}, rpcerrors.RpcINVALID_PARAMS, nonCanonicalPath},
		{"empty path", "Paths", []any{nil}, rpcerrors.RpcINTERNAL, sterilize},
	} {
		t.Run(test.name, func(t *testing.T) {
			fields := map[string]any{
				"TransactionType": "Payment", "Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
				"Destination": destination, "Amount": "100", "Fee": "10", "Sequence": 1,
			}
			fields[test.field] = test.value
			params, err := json.Marshal(map[string]any{"tx_json": fields, "offline": true, "secret": "masterpassphrase"})
			require.NoError(t, err)
			result, rpcErr := (&handlers.SignMethod{}).Handle(ctx, params)
			require.Nil(t, result)
			require.NotNil(t, rpcErr)
			assert.Equal(t, test.code, rpcErr.Code)
			assert.Equal(t, test.message, rpcErr.Message)
		})
	}
}

func TestSign_OfflineParsesHexShorthandsAndEchoesPathTypes(t *testing.T) {
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": {"currency": "USD", "issuer": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", "value": "1"},
			"SendMax": "100",
			"Fee": "10",
			"Sequence": 1,
			"InvoiceID": "0",
			"Memos": [{"Memo": {"MemoData": "616"}}],
			"Paths": [
				[{"account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"}, {"currency": "XRP"}],
				[{"currency": "USD", "issuer": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK"}]
			]
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`)

	result, rpcErr := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, rpcErr)
	resultMap := result.(map[string]any)
	assert.Equal(t, "12000024000000015011000000000000000000000000000000000000000000000000000000000000000061D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A69400000000000006473210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074473045022100C25C04D09AF06B4B4D39EAE1F7AAA7953860C22A54B80A4C3789FC610C98AA19022042737E1B489F8FBAEF3A55D419BD9C6B529D0F9263B78D3F0083316C116C87C48114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90FF9EA7D020616E1F1011201F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F100000000000000000000000000000000000000000FF300000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F00", resultMap["tx_blob"])

	txJSON := resultMap["tx_json"].(map[string]any)
	assert.Equal(t, strings.Repeat("0", 64), txJSON["InvoiceID"])
	memos, err := json.Marshal(txJSON["Memos"])
	require.NoError(t, err)
	assert.JSONEq(t, `[{"Memo":{"MemoData":"0616"}}]`, string(memos))
	paths, err := json.Marshal(txJSON["Paths"])
	require.NoError(t, err)
	assert.JSONEq(t, `[
		[{"account":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","type":1},{"currency":"XRP","type":16}],
		[{"currency":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","type":48}]
	]`, string(paths))
}

func TestSign_OfflineHexAccountsMatchRippled(t *testing.T) {
	tests := []struct {
		name     string
		txJSON   string
		variants []string
		blob     string
	}{
		{
			name:   "zero DomainID",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":"1000","Fee":"10","Sequence":1,"DomainID":"0"}`,
			variants: []string{
				`{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh\u0000tail","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK\u0000tail","Amount":"1000","Fee":"10","Sequence":1,"DomainID":"0\u0000tail"}`,
			},
			blob: "1200002400000001502200000000000000000000000000000000000000000000000000000000000000006140000000000003E868400000000000000A73210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074463044022069D40FA18604D9EB3EF841C84C6F5D1F6AEC3A990AF2B3F74F3458320260028A022035A82EE01310929A9390114CC1D4AEB429A214F7A221733DF2DA8692710832EE8114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F",
		},
		{
			name:   "lowercase hex path account",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","value":"1"},"Fee":"10","Sequence":1,"SendMax":"100","Paths":[[{"account":"f51dfc2a09d62cbba1dfbdd4691dac96ad98b90f"}]]}`,
			variants: []string{
				`{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency\u0000suffix":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","value":"1"},"Fee":"10","Sequence":1,"SendMax":"100","Paths\u0000suffix":[[{"account\u0000suffix":"f51dfc2a09d62cbba1dfbdd4691dac96ad98b90f"}]]}`,
			},
			blob: "120000240000000161D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A69400000000000006473210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074473045022100E78261582FD623E309154478C60241214DE345245F7CD78FF12863582BAE23E002204C901011AFA8D202E4F0DFA911EE132D1CC0DE428D8A3F9E455BB1D5FF7A95F58114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F011201F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F00",
		},
		{
			name:   "zero path issuer",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","value":"1"},"Fee":"10","Sequence":1,"SendMax":"100","Paths":[[{"currency":"USD","issuer":"0"}]]}`,
			blob:   "120000240000000161D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A69400000000000006473210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074463044022050A82CF0BB816008C5E303B908F7E9782E93EF13E9E3A9E905D32903FC05512E0220268D7424B0603A246158BF8EB3272DC5E4EC762823BBE9FACC81974F0993989B8114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F011210000000000000000000000000555344000000000000",
		},
		{
			name:   "empty path account",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","value":"1"},"Fee":"10","Sequence":1,"SendMax":"100","Paths":[[{"account":"","currency":"USD"}]]}`,
			blob:   "120000240000000161D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A69400000000000006473210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074463044022050A82CF0BB816008C5E303B908F7E9782E93EF13E9E3A9E905D32903FC05512E0220268D7424B0603A246158BF8EB3272DC5E4EC762823BBE9FACC81974F0993989B8114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F011210000000000000000000000000555344000000000000",
		},
		{
			name:   "empty path currency",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","value":"1"},"Fee":"10","Sequence":1,"SendMax":"100","Paths":[[{"account":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","currency":""}]]}`,
			blob:   "120000240000000161D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A69400000000000006473210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074473045022100E78261582FD623E309154478C60241214DE345245F7CD78FF12863582BAE23E002204C901011AFA8D202E4F0DFA911EE132D1CC0DE428D8A3F9E455BB1D5FF7A95F58114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F011201F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F00",
		},
		{
			name:   "hex path account and issuer",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","value":"1"},"Fee":"10","Sequence":1,"SendMax":"100","Paths":[[{"account":"B5F762798A53D543A014CAF8B297CFF8F2F937E8"},{"currency":"USD","issuer":"F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F"}]]}`,
			blob:   "120000240000000161D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A69400000000000006473210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD0207447304502210083BF14838227EE0D5B33C0DE2B9B515525C9A3C48E4A7FF0F19947DB5F319DAD02207B57139C20A74058BFE614958F2A191AF5DE015EBAC32A4DD876548D618980598114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F011201B5F762798A53D543A014CAF8B297CFF8F2F937E8300000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F00",
		},
		{
			name:   "hex Amount issuer",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency":"USD","issuer":"F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F","value":"1"},"Fee":"10","Sequence":1}`,
			blob:   "120000240000000161D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A73210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074473045022100E7893982934199D1C0A8D9C20356DA841A2C19CFDFA529FB523F0882EF0914F202206C31CC3AF14C6B9012067E6E381D087ECECA0252E7C4F2A40028CD962B136D4C8114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F",
		},
		{
			name:   "hex DeliverMin issuer",
			txJSON: `{"TransactionType":"Payment","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Destination":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","Amount":{"currency":"USD","issuer":"rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK","value":"1"},"Fee":"10","Sequence":1,"SendMax":"100","Flags":131072,"DeliverMin":{"currency":"USD","issuer":"F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F","value":"1"}}`,
			blob:   "1200002200020000240000000161D4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A6940000000000000646AD4838D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F73210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074473045022100C46C8766C1F0AC672C392E3728F543D6BBDA4E972DE70A2CA8E2028A961F31750220304605FCC37BC05AC0069851C8C3923165DE248E68F6D3B9D4C31B1BC9180CDC8114B5F762798A53D543A014CAF8B297CFF8F2F937E88314F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F",
		},
		{
			name:   "hex LimitAmount issuer",
			txJSON: `{"TransactionType":"TrustSet","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Fee":"10","Sequence":1,"LimitAmount":{"currency":"USD","issuer":"F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F","value":"10"}}`,
			blob:   "120014240000000163D4C38D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A73210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074463044022027E49403304575ECB870D9076952E5216FAED9F0034E7089E654886591A9C27802204BF02D805A1678610B1D7D1B0B30D24B51BC254F4E4993EA4445495C289165288114B5F762798A53D543A014CAF8B297CFF8F2F937E8",
		},
		{
			name:   "hex TakerGets issuer",
			txJSON: `{"TransactionType":"OfferCreate","Account":"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh","Fee":"10","Sequence":1,"TakerPays":"100","TakerGets":{"currency":"USD","issuer":"F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F","value":"10"}}`,
			blob:   "120007240000000164400000000000006465D4C38D7EA4C680000000000000000000000000005553440000000000F51DFC2A09D62CBBA1DFBDD4691DAC96AD98B90F68400000000000000A73210330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD02074473045022100C5A74D5683DCC4EF5C6A5678EA5A33E0A3FE918AABE15CF253F3F1E2D568C0E5022074BB32EA77020CB4D83CEC5D6E3C993F2550ABEDAD9622287055DACAD2BBEA5C8114B5F762798A53D543A014CAF8B297CFF8F2F937E8",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, txJSON := range append([]string{tc.txJSON}, tc.variants...) {
				params := json.RawMessage(`{"secret":"masterpassphrase","offline":true,"tx_json":` + txJSON + `}`)
				result, rpcErr := (&handlers.SignMethod{}).Handle(signingEnabledContext(&types.RpcContext{Context: context.Background(), ApiVersion: types.ApiVersion1}), params)
				require.Nil(t, rpcErr)
				assert.Equal(t, tc.blob, result.(map[string]any)["tx_blob"])
			}
		})
	}
}

func TestSign_SrcActNotFound(t *testing.T) {
	// Online signing requires the source account to exist in the current
	// ledger. Matches rippled transactionPreProcessImpl
	// (TransactionSign.cpp:458-465) -> rpcSRC_ACT_NOT_FOUND.
	mock := newMockLedgerService()
	mock.accountInfoErr = svcerr.ErrAccountNotFound
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// Sequence and Fee supplied: the existence check must still fire.
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_NOT_FOUND, err.Code)
	assert.Equal(t, "srcActNotFound", err.ErrorString)
	assert.Equal(t, "Source account not found.", err.Message)
}

func TestSign_AutofillSequence(t *testing.T) {
	// Online signing with Sequence absent auto-fills it from account state.
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1"
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	txJson := resultMap["tx_json"].(map[string]any)
	// The mock account state reports Sequence 1.
	assert.Equal(t, uint32(1), txJson["Sequence"])
}

func TestSign_Offline_MissingSequence(t *testing.T) {
	// Offline callers must supply Sequence themselves. Matches rippled
	// transactionPreProcessImpl (TransactionSign.cpp:451-452).
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Equal(t, "Missing field 'tx_json.Sequence'.", err.Message)
}

func TestSign_Offline_MissingFee(t *testing.T) {
	// Offline callers must supply Fee themselves. Matches rippled
	// checkFee with doAutoFill == false (TransactionSign.cpp:893-894).
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Equal(t, "Missing field 'tx_json.Fee'.", err.Message)
}

func TestSign_TicketSequence_AutofillsSequenceZero(t *testing.T) {
	// A present TicketSequence supplies the sequence: the autofilled
	// Sequence must be 0 (rippled TransactionSign.cpp:469-483).
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"TicketSequence": 7
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1"
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	txJson := resultMap["tx_json"].(map[string]any)
	assert.Equal(t, uint32(0), txJson["Sequence"])
}

func TestSign_Metadata(t *testing.T) {
	handler := &handlers.SignMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleUser, handler.RequiredRole())
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := handler.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// Sign: fee_mult_max / fee_div_max Tests

func TestSign_FeeMultMax_DefaultAccepted(t *testing.T) {
	// With default fee_mult_max=10 and fee_div_max=1, a baseFee of 10
	// should be accepted (10 <= 10*10/1 = 100).
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	// No Fee in tx_json, auto-fill will kick in
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": false
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	txJson := resultMap["tx_json"].(map[string]any)
	// Fee should have been auto-filled
	assert.Equal(t, "10", txJson["Fee"])
}

func TestSign_FeeMultMax_ZeroRejects(t *testing.T) {
	// fee_mult_max=0 means limit = baseFee * 0 / 1 = 0.
	// Since networkFee (10) > 0, should return rpcHIGH_FEE.
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"fee_mult_max": 0
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcHIGH_FEE, err.Code)
	assert.Contains(t, err.Message, "exceeds the requested tx limit")
}

func TestSign_FeeDivMax_LargeRejects(t *testing.T) {
	// fee_div_max=100 means limit = baseFee * 10 / 100 = 1.
	// Since networkFee (10) > 1, should return rpcHIGH_FEE.
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"fee_div_max": 100
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcHIGH_FEE, err.Code)
	assert.Contains(t, err.Message, "exceeds the requested tx limit")
}

func TestSign_FeeMultMax_NegativeRejectsInvalidParams(t *testing.T) {
	// Negative fee_mult_max should return rpcINVALID_PARAMS when Fee is
	// autofilled. Matches rippled: mult < 0 -> rpcINVALID_PARAMS
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"fee_mult_max": -1
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "fee_mult_max")
	assert.Contains(t, err.Message, "a positive integer")
}

func TestSign_FeeDivMax_ZeroRejectsInvalidParams(t *testing.T) {
	// fee_div_max=0 should return rpcINVALID_PARAMS (not positive) when
	// Fee is autofilled. Matches rippled: div <= 0 -> rpcINVALID_PARAMS
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"fee_div_max": 0
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "fee_div_max")
	assert.Contains(t, err.Message, "a positive integer")
}

func TestSign_FeeDivMax_NegativeRejectsInvalidParams(t *testing.T) {
	// Negative fee_div_max should return rpcINVALID_PARAMS when Fee is
	// autofilled.
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"fee_div_max": -5
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
	assert.Contains(t, err.Message, "fee_div_max")
}

func TestSign_FeeMultMax_FloatRejectsHighFee(t *testing.T) {
	// Float fee_mult_max should return rpcHIGH_FEE (not rpcINVALID_PARAMS)
	// when Fee is autofilled. Matches rippled: isInt() false -> rpcHIGH_FEE
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"fee_mult_max": 1.5
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcHIGH_FEE, err.Code)
	assert.Contains(t, err.Message, "fee_mult_max")
	assert.Contains(t, err.Message, "a positive integer")
}

func TestSign_FeeMultMax_StringRejectsHighFee(t *testing.T) {
	// String fee_mult_max should return rpcHIGH_FEE when Fee is autofilled.
	mock := newMockLedgerService()
	services := types.NewTestServiceGraph(&types.ServiceContainer{Ledger: mock})

	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Sequence": 1
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"fee_mult_max": "ten"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcHIGH_FEE, err.Code)
	assert.Contains(t, err.Message, "fee_mult_max")
}

func TestSign_FeeAlreadySet_IgnoresFeeMultMax(t *testing.T) {
	// When Fee is already set in tx_json, fee_mult_max / fee_div_max are
	// never inspected — even invalid values pass. Matches rippled checkFee
	// returning before reading them.
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	// fee_mult_max="garbage" would reject on the autofill path, but Fee
	// is provided so it is never read.
	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1,
			"LastLedgerSequence": 100
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true,
		"fee_mult_max": "garbage"
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err, "fee_mult_max must not be read when Fee is in tx_json")
	require.NotNil(t, result)
}

// Sign: DeliverMax injection Tests

func TestSign_DeliverMax_APIv1(t *testing.T) {
	// API v1: DeliverMax should be added for Payment, Amount kept
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1,
			"LastLedgerSequence": 100
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err)

	resultMap := result.(map[string]any)
	txJson := resultMap["tx_json"].(map[string]any)

	// API v1: Amount is kept, DeliverMax is added
	assert.Equal(t, "1000000", txJson["Amount"])
	assert.Equal(t, "1000000", txJson["DeliverMax"])
}

func TestSign_DeliverMax_APIv2(t *testing.T) {
	// API v2: DeliverMax replaces Amount for Payment
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion2,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1,
			"LastLedgerSequence": 100
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err)

	resultMap := result.(map[string]any)
	txJson := resultMap["tx_json"].(map[string]any)

	// API v2: Amount removed, DeliverMax added
	_, hasAmount := txJson["Amount"]
	assert.False(t, hasAmount, "API v2 should remove Amount for Payment")
	assert.Equal(t, "1000000", txJson["DeliverMax"])

	// API v2: hash at root level
	assert.Contains(t, resultMap, "hash")
}

func TestSign_NoDeliverMax_NonPayment(t *testing.T) {
	// Non-Payment: no DeliverMax regardless of API version
	handler := &handlers.SignMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "AccountSet",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Fee": "10",
			"Sequence": 1,
			"LastLedgerSequence": 100
		},
		"passphrase": "masterpassphrase",
		"key_type": "secp256k1",
		"offline": true
	}`)
	result, err := handler.Handle(signingEnabledContext(ctx), params)
	require.Nil(t, err)

	resultMap := result.(map[string]any)
	txJson := resultMap["tx_json"].(map[string]any)
	_, hasDeliverMax := txJson["DeliverMax"]
	assert.False(t, hasDeliverMax, "Non-Payment should not have DeliverMax")
}

// SignFor Tests

func TestSignFor_MissingAccount(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"secret": "sn3nxiW7v8KXzPzAqzyHXbSSKNuN9"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Contains(t, err.Message, "account")
}

func TestSignFor_MissingTxJson(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"secret": "sn3nxiW7v8KXzPzAqzyHXbSSKNuN9"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Contains(t, err.Message, "tx_json")
}

func TestSignFor_MissingCredentials(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "10",
			"Sequence": 1
		}
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Contains(t, err.Message, "Missing field 'secret'.")
}

func TestSignFor_InvalidAccountAddress(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"account": "invalid_address",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000"
		},
		"secret": "sn3nxiW7v8KXzPzAqzyHXbSSKNuN9"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	// rippled's transactionSignFor emits srcActMalformed with
	// "Invalid field 'account'." for an unparseable signer account.
	assert.Equal(t, rpcerrors.RpcSRC_ACT_MALFORMED, err.Code)
	assert.Equal(t, "srcActMalformed", err.ErrorString)
	assert.Equal(t, "Invalid field 'account'.", err.Message)
}

// rippled's transactionSignFor validates the signer account before checking
// tx_json presence, so a malformed account with no tx_json is srcActMalformed,
// not a missing-field error.
func TestSignFor_InvalidAccountPrecedesMissingTxJson(t *testing.T) {
	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	params := json.RawMessage(`{
		"account": "invalid_address",
		"secret": "sn3nxiW7v8KXzPzAqzyHXbSSKNuN9"
	}`)
	_, err := handler.Handle(signingEnabledContext(ctx), params)
	require.NotNil(t, err)
	assert.Equal(t, rpcerrors.RpcSRC_ACT_MALFORMED, err.Code)
	assert.Equal(t, "srcActMalformed", err.ErrorString)
	assert.Equal(t, "Invalid field 'account'.", err.Message)
}

func TestSignFor_InvalidKeyType(t *testing.T) {
	handler := &handlers.SignForMethod{}
	params := json.RawMessage(`{
		"account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Sequence": 1,
			"Fee": "10"
		},
		"seed_hex": "DEDCE9CE67B451D852FD4E846FCDE31C",
		"key_type": "invalid",
		"offline": true
	}`)

	// Signing commands validate key_type with the default API version, so
	// every version reports the v1 invalid-field error.
	for _, apiVersion := range []int{types.ApiVersion1, types.ApiVersion2, types.ApiVersion3} {
		ctx := &types.RpcContext{Context: context.Background(), ApiVersion: apiVersion}
		_, err := handler.Handle(signingEnabledContext(ctx), params)
		require.NotNil(t, err)
		assert.Equal(t, rpcerrors.RpcINVALID_PARAMS, err.Code)
		assert.Equal(t, "Invalid field 'key_type'.", err.Message)
	}
}

func TestSignFor_ValidMultiSign(t *testing.T) {
	// First generate a wallet to get the signer's account address from passphrase
	proposeHandler := &handlers.WalletProposeMethod{}
	proposeCtx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}
	proposeResult, proposeErr := proposeHandler.Handle(proposeCtx, json.RawMessage(`{"passphrase": "masterpassphrase"}`))
	require.Nil(t, proposeErr)
	signerAccount := proposeResult.(map[string]any)["account_id"].(string)

	handler := &handlers.SignForMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
	}

	paramsMap := map[string]any{
		"account": signerAccount,
		"tx_json": map[string]any{
			"TransactionType": "Payment",
			"Account":         "rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B",
			"Destination":     "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount":          "1000000",
			"Fee":             "10",
			"Sequence":        uint32(1),
		},
		"passphrase": "masterpassphrase",
		"key_type":   "secp256k1",
	}
	paramsJSON, _ := json.Marshal(paramsMap)

	result, err := handler.Handle(signingEnabledContext(ctx), paramsJSON)
	require.Nil(t, err, "sign_for should succeed: %v", err)
	require.NotNil(t, result)

	resultMap := result.(map[string]any)
	assert.Contains(t, resultMap, "tx_blob")
	assert.Contains(t, resultMap, "tx_json")

	// Verify Signers array exists
	txJson := resultMap["tx_json"].(map[string]any)
	signers, ok := txJson["Signers"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, signers, 1)

	// Verify SigningPubKey is empty (required for multi-sign)
	assert.Equal(t, "", txJson["SigningPubKey"])
}

func TestSignFor_Metadata(t *testing.T) {
	handler := &handlers.SignForMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleUser, handler.RequiredRole())
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := handler.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}

// SubmitMultisigned Tests

func TestSubmitMultisigned_MissingTxJson(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Contains(t, err.Message, "tx_json")
}

func TestSubmitMultisigned_MissingAccount(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "12",
			"Sequence": 1,
			"SigningPubKey": "",
			"Signers": []
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Contains(t, err.Message, "Account")
}

func TestSubmitMultisigned_NonEmptySigningPubKey(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "12",
			"Sequence": 1,
			"SigningPubKey": "0330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD020",
			"Signers": []
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Contains(t, err.Message, "SigningPubKey")
}

func TestSubmitMultisigned_EmptySignersArray(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "12",
			"Sequence": 1,
			"SigningPubKey": "",
			"Signers": []
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Contains(t, err.Message, "Signers array may not be empty")
}

func TestSubmitMultisigned_InvalidSignerFormat(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "12",
			"Sequence": 1,
			"SigningPubKey": "",
			"Signers": [
				{
					"InvalidField": "value"
				}
			]
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, "Field 'tx_json.Signers.InvalidField' is unknown.", err.Message)
}

func TestSubmitMultisigned_MissingSignerAccount(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "12",
			"Sequence": 1,
			"SigningPubKey": "",
			"Signers": [
				{
					"Signer": {
						"SigningPubKey": "0330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD020",
						"TxnSignature": "DEADBEEF"
					}
				}
			]
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, "Error at 'tx_json.Signers.[0].Signer'. Object 'Signer' contents did not meet requirements for that type.", err.Message)
}

func TestSubmitMultisigned_MissingSigningPubKey(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "12",
			"Sequence": 1,
			"SigningPubKey": "",
			"Signers": [
				{
					"Signer": {
						"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
						"TxnSignature": "DEADBEEF"
					}
				}
			]
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, "Error at 'tx_json.Signers.[0].Signer'. Object 'Signer' contents did not meet requirements for that type.", err.Message)
}

func TestSubmitMultisigned_MissingTxnSignature(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"Fee": "12",
			"Sequence": 1,
			"SigningPubKey": "",
			"Signers": [
				{
					"Signer": {
						"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
						"SigningPubKey": "0330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD020"
					}
				}
			]
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, "Error at 'tx_json.Signers.[0].Signer'. Object 'Signer' contents did not meet requirements for that type.", err.Message)
}

func TestSubmitMultisigned_SortsSigners(t *testing.T) {
	mock := newMockLedgerServiceSubmit()
	services := newSubmitTestServices(mock)

	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   services,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B",
			"Destination": "rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B",
			"Amount": "1000000",
			"SigningPubKey": "",
			"Fee": "10",
			"Sequence": 1,
			"Signers": [
				{
					"Signer": {
						"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
						"SigningPubKey": "0330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD020",
						"TxnSignature": "DEADBEEF"
					}
				},
				{
					"Signer": {
						"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
						"SigningPubKey": "0330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD020",
						"TxnSignature": "DEADBEEF"
					}
				}
			]
		}
	}`)
	var request map[string]any
	require.NoError(t, json.Unmarshal(params, &request))
	signMultisignedTxJSON(t, request["tx_json"].(map[string]any))
	params, marshalErr := json.Marshal(request)
	require.NoError(t, marshalErr)
	result, err := handler.Handle(ctx, params)
	require.Nil(t, err)
	signers := result.(map[string]any)["tx_json"].(map[string]any)["Signers"].([]any)
	require.Len(t, signers, 2)
	first := signers[0].(map[string]any)["Signer"].(map[string]any)["Account"]
	second := signers[1].(map[string]any)["Signer"].(map[string]any)["Account"]
	assert.Equal(t, "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", first)
	assert.Equal(t, "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK", second)
}

func TestSubmitMultisigned_LedgerServiceUnavailable(t *testing.T) {
	handler := &handlers.SubmitMultisignedMethod{}
	ctx := &types.RpcContext{
		Context:    context.Background(),
		ApiVersion: types.ApiVersion1,
		Services:   nil,
	}

	params := json.RawMessage(`{
		"tx_json": {
			"TransactionType": "Payment",
			"Account": "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
			"Destination": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
			"Amount": "1000000",
			"SigningPubKey": "",
			"Signers": [
				{
					"Signer": {
						"Account": "rPMh7Pi9ct699iZUTWaytJUoHcJ7cgyziK",
						"SigningPubKey": "0330E7FC9D56BB25D6893BA3F317AE5BCF33B3291BD63DB32654A313222F7FD020",
						"TxnSignature": "DEADBEEF"
					}
				}
			]
		}
	}`)
	_, err := handler.Handle(ctx, params)
	require.NotNil(t, err)
	assert.Equal(t, "Internal error.", err.Message)
}

func TestSubmitMultisigned_Metadata(t *testing.T) {
	handler := &handlers.SubmitMultisignedMethod{}

	t.Run("RequiredRole", func(t *testing.T) {
		assert.Equal(t, types.RoleUser, handler.RequiredRole())
	})

	t.Run("SupportedApiVersions", func(t *testing.T) {
		versions := handler.SupportedApiVersions()
		assert.Contains(t, versions, types.ApiVersion1)
		assert.Contains(t, versions, types.ApiVersion2)
		assert.Contains(t, versions, types.ApiVersion3)
	})
}
