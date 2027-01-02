package service

import (
	"fmt"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/codec/binarycodec"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/genesis"
	"github.com/LeJamon/go-xrpl/internal/ledger/openledger"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/all"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/protocol"
	"github.com/stretchr/testify/require"
)

func setFeeParent(t *testing.T, cfg genesis.Config) *ledger.Ledger {
	t.Helper()
	g, err := genesis.Create(cfg)
	require.NoError(t, err)
	parent, err := ledger.FromGenesis(g.Header, g.StateMap, g.TxMap, drops.DefaultFees())
	require.NoError(t, err)
	for n := uint32(2); n <= 256; n++ {
		built, err := openledger.BuildClosedLedger(parent, nil, openledger.BuildConfig{
			CloseTime: protocol.FromRippleTime(600000000 + (n-2)*10),
			Apply:     openledger.ApplyConfig{Rules: parent.Rules()},
		})
		require.NoError(t, err)
		parent = built.Ledger
	}
	return parent
}

func TestSetFeeAmountConsensus(t *testing.T) {
	all.RegisterAll()
	issuerID := [20]byte{19: 42}
	issuer, err := addresscodec.EncodeAccountIDToClassicAddress(issuerID[:])
	require.NoError(t, err)
	assets := []struct {
		name  string
		value any
	}{
		{"USD", map[string]any{"currency": "USD", "issuer": issuer, "value": "51"}},
		{"MPT", map[string]any{"mpt_issuance_id": "00000001000000000000000000000000000000000000002A", "value": "51"}},
		{"XRP", "51"},
		{"zero", "0"},
	}
	// Child hashes from rippled 3.5.0, by asset and then by schedule field.
	for _, profile := range []struct {
		name   string
		rules  [][32]byte
		hashes [4][3]string
	}{
		{"XRPFees", [][32]byte{amendment.FeatureXRPFees}, [4][3]string{
			{"CF9B174455B3DBC7F2858C15A1DCBBBDB1C983DD6393F9DD0296D6065E1EF907", "21DB8ECDF37A81E96DDF784896FA59A47F48E159294B444064DC4399449FE902", "89B8173BE70FEBA4F0EB3B494599F6C974CF5C31AC884B6AC11C472E3FC0E0E5"},
			{"6E0406A10DA49A22422DB67608833CC56590332730F6CBBF2AADF45CC2BA55D7", "5264A2C76D1A4319D79E5DED9A2C9DBAB0AB00E83D6093519E330FBC3AC74C5C", "C3A09D4629355D6316DC8596442627FEDF6EE4BECF99161BF5FEDE2BFA3A8BAA"},
			{"7D060BA47258433236B45042F44A190AEB09B3A6B768AFFCA2FEAC861364177F", "485141FBA7824D27648A62E95953EF4DBB1DC3B2E9D825333284B745664BA40B", "BF076AD5B53C4895E0E4422D18B3F91CF9504D76D20DA771F8AA2E6CE7C7A312"},
			{"A9A9AD8D3AC01D35A0ED06DF107DDB912D13C3870AA2AB70E50BA494DF49AA05", "BE4DAD1D10543D857AA970C5B4295444BC0D5F8BDD662924F3A0D57B20C757BE", "421EA76FA7B00B556B82A521A7320D728707A960EA9662A817E93B07654F26B6"},
		}},
		{"SmartEscrow", [][32]byte{amendment.FeatureXRPFees, amendment.FeatureSmartEscrow}, [4][3]string{
			{"CAD9CA14C2AC0672AAE00C00D0CD4A882ECC30213D3D9BD64A9CE3DCE6483466", "7D9FF39EAFFE91217AC8A255A04ECF228A6833BBCA48596F471386E98EFFF5A5", "CB08FE2E98D55AD7D04293677C1CB7FFEE70B0289726789C713DF19C7CB83F64"},
			{"AB15D678A5ADD4FCD6D978F5867FB7CE6DD8B140B2BF1D7C91AB6496A5E69C0A", "64394FE54E678831BB8D4F0FC096E1E03FC10E4ED07404E9FA66684B8A04988B", "232DBA50F30590F4F781EA4B53C8869E5083AD90E160284D8A14C45EC2086FDD"},
			{"897EE93CF3305C06F729B3F7566AC38D87C191C483F1080F9D5A2DADAA4C0B9C", "493347AEF6F0050EBB0FBBBB9DDE0E6F972315008D38CAD1A5D2404455E6F060", "9C558A8846076C9F8514058CBFA22BC8661D955515E5BDA5F379AB08F75D24C1"},
			{"BF218304A4BD8FB5197F3E64C997F7242D5E7E1096374ABCB9605F86033E3A28", "9BFD3CD184EFE036FD7F502CFE9BAC5F9FE6B6CABC6D4000FBA86356028FD78F", "482BDFEDEE9BFA1D369BCD645E2495A8BE636F4BF3C80B51EC97C5ECBF6A7736"},
		}},
		{"MPTokens", [][32]byte{amendment.FeatureXRPFees, amendment.FeatureLendingProtocol, amendment.FeaturePermissionDelegationV1_1, amendment.FeatureMPTokensV1}, [4][3]string{
			{"6AFA8F0E2336CA90CC79380C4650252665E5CB06D2C762A1BE0682C7E4BF398C", "AB20B45D6F9FC9C75F7B5550046FA87D09728DFC705BC3055EF52A4AD11710BA", "8AFF0C9F91BCDBBFC6E7516ED95E496B55D2E4C9DC63F8EC5E14239C7063A1FF"},
			{"39D877042D2368D88BBBF7C409E587146920F63DF973CEBF809FBD945CB84455", "105E156C29162C7FDC5E245F6ECB72D413A8B5F90FB4FB34B0458F9D38220BCE", "334D8D5ECDF5077A642B51CE70783805E3601AEC892DD0578B1A1677607DB9DB"},
			{"47651F36F678E4009FAD572C9C192F5A70FFFEECC1E26472D1FD83B6C2E8089C", "45C8A84DC8DE4A9FB1908F691ABE2B84E14B9717D5865BE32D74530F68CA165C", "F489DFBD12CB6C41199D40500A8893F6BD3713C069363F7C83029D6B6F8C78AF"},
			{"E83D7035B357E457ABD7F65A8C80F4DC551F668005202DBEAD2C845A5C8B7ABA", "4E4F0E429D51314C8646E4E06756AA540C60F8779A3C0F2C1D2AB90470C62222", "FA0E091AD94AD98BD383FC246B655B3467DDA5C58FC09916D09ABD7849BB1494"},
		}},
	} {
		cfg := genesis.DefaultConfig()
		cfg.Amendments = profile.rules
		parent := setFeeParent(t, cfg)
		for i, asset := range assets {
			for j, field := range []string{"BaseFeeDrops", "ReserveBaseDrops", "ReserveIncrementDrops"} {
				t.Run(profile.name+"/"+asset.name+"/"+field, func(t *testing.T) {
					fields := map[string]any{
						"TransactionType": "SetFee", "Account": protocol.ZeroAccount, "Sequence": uint32(0), "Fee": "0", "SigningPubKey": "", "LedgerSequence": uint32(257),
						"BaseFeeDrops": "42", "ReserveBaseDrops": "1234567", "ReserveIncrementDrops": "7654321",
					}
					if parent.Rules().Enabled(amendment.FeatureSmartEscrow) {
						fields["GasLimit"], fields["BytecodeSizeLimit"], fields["GasPrice"] = uint32(100), uint32(200), uint32(300)
					}
					fields[field] = asset.value
					blob, err := binarycodec.EncodeBytes(fields)
					require.NoError(t, err)
					svc, err := New(Config{GenesisConfig: cfg, Table: amendment.NewTable()})
					require.NoError(t, err)
					require.NoError(t, svc.Start())
					defer svc.Stop()
					require.NoError(t, svc.SwitchToPreferredLedger(parent))
					svc.SetValidatedLedgerAt(256, parent.Hash(), parent.CloseTime())
					_, err = svc.AcceptConsensusResult(t.Context(), parent, [][]byte{blob}, nil, protocol.FromRippleTime(600002550), true)
					require.NoError(t, err)
					child := svc.GetClosedLedger()
					require.Equal(t, profile.hashes[i][j], fmt.Sprintf("%X", child.Hash()))
					require.EqualValues(t, 1, child.TxCount())
					parsed, err := tx.ParseFromBinary(blob)
					require.NoError(t, err)
					require.Equal(t, ter.TesSUCCESS, parsed.(*pseudo.SetFee).PreclaimPseudo(parent.Rules()))
					id, err := tx.ComputeTransactionHash(parsed)
					require.NoError(t, err)
					stored, found, err := child.GetTransaction(id)
					require.NoError(t, err)
					require.True(t, found)
					accepted := ParseAcceptedTransaction(stored)
					require.NoError(t, accepted.ParseError())
					require.Equal(t, blob, accepted.TransactionBlob())
					require.Equal(t, ter.TesSUCCESS, accepted.Result())

					raw, err := child.Read(keylet.Fees())
					require.NoError(t, err)
					decoded, err := binarycodec.DecodeBytesAllowOverCap(raw)
					require.NoError(t, err)
					require.Equal(t, asset.value, decoded[field])
					encoded, err := binarycodec.EncodeDecodedFields(decoded)
					require.NoError(t, err)
					require.Equal(t, raw, encoded)
					settings, err := state.ParseFeeSettings(raw)
					require.NoError(t, err)
					encoded, err = state.SerializeFeeSettings(settings)
					require.NoError(t, err)
					require.Equal(t, raw, encoded)

					prior := parent.Fees()
					want := [3]drops.XRPAmount{42, 1234567, 7654321}
					switch asset.name {
					case "XRP":
						want[j] = 51
					case "zero":
						want[j] = 0
					default:
						want[j] = [3]drops.XRPAmount{prior.Base, prior.Reserve, prior.Increment}[j]
					}
					fees, err := child.FeesContext(t.Context())
					require.NoError(t, err)
					require.Equal(t, want, [3]drops.XRPAmount{fees.Base, fees.Reserve, fees.Increment})
					require.Equal(t, fees, settings.ApplyTo(prior))
					if _, issued := asset.value.(map[string]any); issued {
						stateMap, err := child.StateMapSnapshot()
						require.NoError(t, err)
						txMap, err := child.TxMapSnapshot()
						require.NoError(t, err)
						_, err = ledger.NewClosedFromHeaderContext(t.Context(), child.Header(), stateMap, txMap, prior)
						require.ErrorIs(t, err, state.ErrInvalidFeeSettings)
					}
					if parent.Rules().Enabled(amendment.FeatureSmartEscrow) {
						require.Equal(t, drops.SmartEscrowFees{GasLimit: 100, BytecodeSizeLimit: 200, GasPrice: 300}, fees.SmartEscrow)
					}
				})
			}
		}
	}
}
