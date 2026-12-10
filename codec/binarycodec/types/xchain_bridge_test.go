package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// doorAccountID is the AccountID of r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p.
var doorAccountID = []byte{
	83, 223, 129, 195, 127, 70, 21, 146, 66, 247, 202, 145,
	99, 224, 159, 4, 64, 41, 204, 18,
}

// issuerAccountID is the AccountID of rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn.
var issuerAccountID = []byte{
	174, 18, 58, 133, 86, 243, 207, 145, 21, 71,
	17, 55, 106, 251, 15, 137, 79, 131, 43, 61,
}

// xrpXrpBridgeJSON is an XRP→XRP bridge in rippled's JSON shape: door
// accounts as address strings, issues as Issue objects.
func xrpXrpBridgeJSON() map[string]any {
	return map[string]any{
		"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
		"LockingChainIssue": map[string]any{"currency": "XRP"},
		"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
		"IssuingChainIssue": map[string]any{"currency": "XRP"},
	}
}

// xrpXrpBridgeBytes is the rippled wire form of xrpXrpBridgeJSON:
// STAccount (VL 0x14 + 20 bytes) then STIssue (20 zero bytes for XRP), twice.
func xrpXrpBridgeBytes() []byte {
	side := append([]byte{0x14}, doorAccountID...)
	side = append(side, make([]byte, 20)...)
	return append(append([]byte{}, side...), side...)
}

// iouBridgeBytes is a bridge whose issuing side carries an IOU issue
// (currency + issuer, 40 bytes).
func iouBridgeBytes() []byte {
	out := append([]byte{0x14}, doorAccountID...)
	out = append(out, make([]byte, 20)...) // locking issue: XRP
	out = append(out, 0x14)
	out = append(out, doorAccountID...)
	out = append(out, []byte{
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 85, 83, 68, 0, 0, 0, 0, 0, // "USD"
	}...)
	out = append(out, issuerAccountID...)
	return out
}

func iouBridgeJSON() map[string]any {
	return map[string]any{
		"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
		"LockingChainIssue": map[string]any{"currency": "XRP"},
		"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
		"IssuingChainIssue": map[string]any{
			"currency": "USD",
			"issuer":   "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn",
		},
	}
}

func TestXChainBridge_FromJson(t *testing.T) {
	tt := []struct {
		name string
		json any
		want []byte
		err  bool
	}{
		{
			name: "valid XRP-XRP bridge",
			json: xrpXrpBridgeJSON(),
			want: xrpXrpBridgeBytes(),
		},
		{
			name: "empty currency is native XRP",
			json: func() map[string]any {
				bridge := xrpXrpBridgeJSON()
				bridge["LockingChainIssue"] = map[string]any{"currency": ""}
				return bridge
			}(),
			want: xrpXrpBridgeBytes(),
		},
		{
			name: "all-zero hex currency is native XRP",
			json: func() map[string]any {
				bridge := xrpXrpBridgeJSON()
				bridge["LockingChainIssue"] = map[string]any{"currency": "0000000000000000000000000000000000000000"}
				return bridge
			}(),
			want: xrpXrpBridgeBytes(),
		},
		{
			name: "valid bridge with IOU issuing issue",
			json: iouBridgeJSON(),
			want: iouBridgeBytes(),
		},
		{
			name: "valid bridge with 0xA three-character currency",
			json: func() map[string]any {
				bridge := xrpXrpBridgeJSON()
				bridge["IssuingChainIssue"] = map[string]any{
					"currency": "0xA",
					"issuer":   "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn",
				}
				return bridge
			}(),
			want: mustDecodeHex("1453DF81C37F46159242F7CA9163E09F044029CC1200000000000000000000000000000000000000001453DF81C37F46159242F7CA9163E09F044029CC120000000000000000000000003078410000000000AE123A8556F3CF91154711376AFB0F894F832B3D"),
		},
		{
			name: "valid bridge with 0x1 three-character currency",
			json: func() map[string]any {
				bridge := xrpXrpBridgeJSON()
				bridge["IssuingChainIssue"] = map[string]any{
					"currency": "0x1",
					"issuer":   "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn",
				}
				return bridge
			}(),
			want: mustDecodeHex("1453DF81C37F46159242F7CA9163E09F044029CC1200000000000000000000000000000000000000001453DF81C37F46159242F7CA9163E09F044029CC120000000000000000000000003078310000000000AE123A8556F3CF91154711376AFB0F894F832B3D"),
		},
		{
			name: "unknown XRP issue fields are ignored",
			json: func() map[string]any {
				bridge := xrpXrpBridgeJSON()
				bridge["LockingChainIssue"] = map[string]any{"currency": "XRP", "Extra": 1, "Other": 2}
				return bridge
			}(),
			want: xrpXrpBridgeBytes(),
		},
		{
			name: "unknown IOU issue fields are ignored",
			json: func() map[string]any {
				bridge := iouBridgeJSON()
				bridge["IssuingChainIssue"].(map[string]any)["Extra"] = 1
				return bridge
			}(),
			want: iouBridgeBytes(),
		},
		{
			name: "unknown bridge field is rejected",
			json: func() map[string]any {
				bridge := xrpXrpBridgeJSON()
				bridge["Extra"] = 1
				return bridge
			}(),
			err: true,
		},
		{
			name: "MPT issue is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"mpt_issuance_id": "BAADF00DBAADF00DBAADF00DBAADF00DBAADF00DBAADF00D"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "XRP issue with issuer is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "XRP", "issuer": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "empty native currency with issuer is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "", "issuer": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "all-zero native currency with issuer is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "0000000000000000000000000000000000000000", "issuer": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "no-currency spelling is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "1", "issuer": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "no-currency hex is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "0000000000000000000000000000000000000001", "issuer": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "0x-prefixed ISO-looking currency is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "0xUSD", "issuer": "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "0x-prefixed hex currency is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "0x0000000000000000000000005553440000000000", "issuer": "rG1QQv2nh2gr7RCZ1P8YYcBUKCCN633jCn"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "bad XRP currency is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "0000000000000000000000005852500000000000", "issuer": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "issued currency without issuer is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "USD"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "issued currency with XRP sentinel issuer is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrrhoLvTp"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "issued currency with no-account sentinel issuer is rejected",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": map[string]any{"currency": "USD", "issuer": "rrrrrrrrrrrrrrrrrrrrBZbvji"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "invalid LockingChainDoor classic address",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p1",
				"LockingChainIssue": map[string]any{"currency": "XRP"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "issue as plain string is rejected, not parsed as address",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"LockingChainIssue": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
			},
			err: true,
		},
		{
			name: "non-string door does not panic",
			json: map[string]any{
				"LockingChainDoor":  42,
				"LockingChainIssue": map[string]any{"currency": "XRP"},
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "missing field",
			json: map[string]any{
				"LockingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainDoor":  "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p",
				"IssuingChainIssue": map[string]any{"currency": "XRP"},
			},
			err: true,
		},
		{
			name: "not a valid json",
			json: "not a valid json",
			err:  true,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			xcb := &XChainBridge{}
			got, err := xcb.FromJSON(tc.json)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestXChainBridge_ToJson(t *testing.T) {
	tt := []struct {
		name  string
		input []byte
		want  map[string]any
		err   bool
	}{
		{
			name:  "valid XRP-XRP bridge",
			input: xrpXrpBridgeBytes(),
			want:  xrpXrpBridgeJSON(),
		},
		{
			name:  "valid bridge with IOU issuing issue",
			input: iouBridgeBytes(),
			want:  iouBridgeJSON(),
		},
		{
			name: "MPT wire issue is rejected",
			input: func() []byte {
				issue, err := (&Issue{}).FromJSON(map[string]any{
					"mpt_issuance_id": "BAADF00DBAADF00DBAADF00DBAADF00DBAADF00DBAADF00D",
				})
				require.NoError(t, err)
				out := append([]byte{0x14}, doorAccountID...)
				out = append(out, issue...)
				out = append(out, 0x14)
				out = append(out, doorAccountID...)
				return append(out, make([]byte, 20)...)
			}(),
			err: true,
		},
		{
			name: "legacy 80-byte fixed encoding is rejected",
			// Four raw 20-byte values without VL prefixes: the first byte (83)
			// is read as a VL length != 20.
			input: append(append(append(append([]byte{}, doorAccountID...), doorAccountID...), doorAccountID...), doorAccountID...),
			err:   true,
		},
		{
			name:  "truncated bridge",
			input: xrpXrpBridgeBytes()[:30],
			err:   true,
		},
		{
			name:  "empty input",
			input: []byte{},
			err:   true,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			xcb := &XChainBridge{}
			got, err := xcb.ToJSON(testParser(tc.input))
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestXChainBridge_RoundTrip asserts decode(encode(x)) == x and
// encode(decode(b)) == b for both issue shapes.
func TestXChainBridge_RoundTrip(t *testing.T) {
	for _, blob := range [][]byte{xrpXrpBridgeBytes(), iouBridgeBytes()} {
		xcb := &XChainBridge{}
		decoded, err := xcb.ToJSON(testParser(blob))
		require.NoError(t, err)
		reencoded, err := xcb.FromJSON(decoded)
		require.NoError(t, err)
		require.Equal(t, blob, reencoded)
	}
}

func TestXChainBridge_NativeCurrencyAliasesRoundTrip(t *testing.T) {
	for _, currency := range []string{"", "0", "XRP", "0000000000000000000000000000000000000000"} {
		bridge := xrpXrpBridgeJSON()
		bridge["LockingChainIssue"] = map[string]any{"currency": currency}
		encoded, err := (&XChainBridge{}).FromJSON(bridge)
		require.NoError(t, err)
		require.Equal(t, xrpXrpBridgeBytes(), encoded)

		decoded, err := (&XChainBridge{}).ToJSON(testParser(encoded))
		require.NoError(t, err)
		require.Equal(t, xrpXrpBridgeJSON(), decoded)
		reencoded, err := (&XChainBridge{}).FromJSON(decoded)
		require.NoError(t, err)
		require.Equal(t, encoded, reencoded)
	}
}

func TestXChainBridge_ZeroLengthDoors(t *testing.T) {
	const (
		door        = "r3e7qTG44Mg8pHXgxPtyRx286Re5Urtx2p"
		accountZero = "rrrrrrrrrrrrrrrrrrrrrhoLvTp"
	)
	bridgeBytes := func(locking, issuing []byte) []byte {
		var out []byte
		for _, door := range [][]byte{locking, issuing} {
			out = append(out, byte(len(door)))
			out = append(out, door...)
			out = append(out, make([]byte, 20)...)
		}
		return out
	}
	bridgeJSON := func(locking, issuing string) map[string]any {
		bridge := xrpXrpBridgeJSON()
		bridge["LockingChainDoor"] = locking
		bridge["IssuingChainDoor"] = issuing
		return bridge
	}

	for _, tc := range []struct {
		name  string
		input []byte
		want  map[string]any
	}{
		{"empty locking door", bridgeBytes(nil, doorAccountID), bridgeJSON("", door)},
		{"empty issuing door", bridgeBytes(doorAccountID, nil), bridgeJSON(door, "")},
		{"both doors empty", bridgeBytes(nil, nil), bridgeJSON("", "")},
		{"explicit zero door", bridgeBytes(make([]byte, 20), doorAccountID), bridgeJSON(accountZero, door)},
		{"ordinary doors", bridgeBytes(doorAccountID, doorAccountID), bridgeJSON(door, door)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := (&XChainBridge{}).ToJSON(testParser(tc.input))
			require.NoError(t, err)
			require.Equal(t, tc.want, decoded)
			reencoded, err := EncodeDecodedValue("XChainBridge", decoded)
			require.NoError(t, err)
			require.Equal(t, tc.input, reencoded)
		})
	}

	t.Run("JSON door must be an address", func(t *testing.T) {
		_, err := (&XChainBridge{}).FromJSON(bridgeJSON("", door))
		require.ErrorIs(t, err, errNotValidXChainBridge)
		_, err = (&XChainBridge{}).FromJSON(bridgeJSON(door, ""))
		require.ErrorIs(t, err, errNotValidXChainBridge)
	})

	t.Run("invalid nonzero door length", func(t *testing.T) {
		for _, size := range []int{1, 19, 21} {
			_, err := (&XChainBridge{}).ToJSON(testParser(bridgeBytes(make([]byte, size), doorAccountID)))
			require.ErrorIs(t, err, errNotValidXChainBridge, "size %d", size)
		}
	})
}
