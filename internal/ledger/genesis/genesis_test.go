package genesis

import (
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
)

func TestCreateValidatesCloseTimeResolution(t *testing.T) {
	t.Parallel()

	for _, resolution := range []uint32{0, 10, 20, 30, 60, 90, 120} {
		t.Run(strconv.FormatUint(uint64(resolution), 10), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.CloseTimeResolution = resolution
			genesis, err := Create(cfg)
			if err != nil {
				t.Fatalf("Create resolution %d: %v", resolution, err)
			}
			want := resolution
			if want == 0 {
				want = GenesisTimeResolution
			}
			if got := uint32(genesis.Header.CloseTimeResolution); got != want {
				t.Fatalf("CloseTimeResolution = %d, want %d", got, want)
			}
		})
	}

	for _, resolution := range []uint32{1, 9, 11, 255, 256, math.MaxUint32} {
		t.Run(strconv.FormatUint(uint64(resolution), 10), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.CloseTimeResolution = resolution
			if genesis, err := Create(cfg); err == nil || genesis != nil {
				t.Fatalf("Create resolution %d = (%v, %v), want nil ledger and error", resolution, genesis, err)
			}
		})
	}
}

func TestCreateValidatesInitialAccountsBeforeBuilding(t *testing.T) {
	t.Parallel()

	_, firstAddress, err := GenerateAccountIDFromPassphrase("initial-account-one")
	if err != nil {
		t.Fatalf("derive first account: %v", err)
	}

	tests := []struct {
		name     string
		accounts []InitialAccount
		total    uint64
		wantErr  string
	}{
		{
			name: "invalid address",
			accounts: []InitialAccount{
				{Address: "not-an-xrpl-address", Balance: 1},
			},
			wantErr: "failed to decode address",
		},
		{
			name: "duplicate account",
			accounts: []InitialAccount{
				{Address: firstAddress, Balance: 1},
				{Address: firstAddress, Balance: 2},
			},
			wantErr: "duplicate initial account",
		},
		{
			name: "genesis account",
			accounts: []InitialAccount{
				{Address: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", Balance: 1},
			},
			wantErr: "is the genesis account",
		},
		{
			name: "allocation exceeds supply",
			accounts: []InitialAccount{
				{Address: firstAddress, Balance: 101},
			},
			total:   100,
			wantErr: "initial accounts balance exceeds total XRP",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.InitialAccounts = test.accounts
			if test.total != 0 {
				cfg.TotalXRP = test.total
			}
			genesis, err := Create(cfg)
			if err == nil || genesis != nil {
				t.Fatalf("Create = (%v, %v), want nil ledger and error", genesis, err)
			}
			if !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Create error = %q, want substring %q", err, test.wantErr)
			}
		})
	}
}

func TestCreateInitialAccountsConservesSupply(t *testing.T) {
	t.Parallel()

	firstID, firstAddress, err := GenerateAccountIDFromPassphrase("initial-account-one")
	if err != nil {
		t.Fatalf("derive first account: %v", err)
	}
	secondID, secondAddress, err := GenerateAccountIDFromPassphrase("initial-account-two")
	if err != nil {
		t.Fatalf("derive second account: %v", err)
	}

	const total = uint64(1_000)
	cfg := DefaultConfig()
	cfg.TotalXRP = total
	cfg.InitialAccounts = []InitialAccount{
		{Address: firstAddress, Balance: 250},
		{Address: secondAddress, Balance: 125},
	}
	genesis, err := Create(cfg)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	balances := make([]uint64, 0, 3)
	for _, accountID := range [][20]byte{genesis.GenesisAccount, firstID, secondID} {
		item, found, err := genesis.StateMap.Get(keylet.Account(accountID).Key)
		if err != nil {
			t.Fatalf("read account %x: %v", accountID, err)
		}
		if !found {
			t.Fatalf("account %x not found", accountID)
		}
		account, err := state.ParseAccountRoot(item.Data())
		if err != nil {
			t.Fatalf("parse account %x: %v", accountID, err)
		}
		balances = append(balances, account.Balance)
	}

	var sum uint64
	for _, balance := range balances {
		sum += balance
	}
	if sum != total {
		t.Fatalf("account balance sum = %d, want %d", sum, total)
	}
	if genesis.Header.Drops != total {
		t.Fatalf("header drops = %d, want %d", genesis.Header.Drops, total)
	}
}

func TestGenerateGenesisAccountID(t *testing.T) {
	t.Parallel()
	accountID, address, err := GenerateGenesisAccountID()
	if err != nil {
		t.Fatalf("GenerateGenesisAccountID failed: %v", err)
	}

	// The well-known genesis account address
	expectedAddress := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"

	if address != expectedAddress {
		t.Errorf("Genesis address mismatch: got %s, expected %s", address, expectedAddress)
	}

	// Account ID should be 20 bytes, not all zeros
	if accountID == [20]byte{} {
		t.Error("Genesis account ID should not be empty")
	}

	t.Logf("Genesis account: %s", address)
	t.Logf("Genesis account ID: %x", accountID)
}

func TestCreateGenesisLedger(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	genesis, err := Create(cfg)
	if err != nil {
		t.Fatalf("Create genesis failed: %v", err)
	}

	// Verify genesis ledger properties
	if genesis.Header.LedgerIndex != GenesisLedgerSequence {
		t.Errorf("Genesis ledger sequence mismatch: got %d, expected %d",
			genesis.Header.LedgerIndex, GenesisLedgerSequence)
	}

	if genesis.Header.Drops != InitialXRP {
		t.Errorf("Genesis XRP mismatch: got %d, expected %d",
			genesis.Header.Drops, InitialXRP)
	}

	// Parent hash should be all zeros
	if genesis.Header.ParentHash != [32]byte{} {
		t.Error("Genesis parent hash should be all zeros")
	}

	// Ledger hash should not be empty
	if genesis.Header.Hash == [32]byte{} {
		t.Error("Genesis ledger hash should not be empty")
	}

	// State map hash should not be empty
	stateHash, err := genesis.StateMap.Hash()
	if err != nil {
		t.Fatalf("Failed to get state map hash: %v", err)
	}
	if stateHash == [32]byte{} {
		t.Error("Genesis state map hash should not be empty")
	}

	// Verify the state hash matches header
	if genesis.Header.AccountHash != stateHash {
		t.Error("Account hash in header should match state map hash")
	}

	// Genesis account should be the well-known address
	expectedAddress := "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	if genesis.GenesisAddress != expectedAddress {
		t.Errorf("Genesis address mismatch: got %s, expected %s",
			genesis.GenesisAddress, expectedAddress)
	}

	t.Logf("Genesis ledger hash: %x", genesis.Header.Hash)
	t.Logf("Genesis account hash: %x", genesis.Header.AccountHash)
	t.Logf("Genesis tx hash: %x", genesis.Header.TxHash)
	t.Logf("Genesis account: %s", genesis.GenesisAddress)
}

func TestCreateGenesisLedgerWithAmendments(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()

	// Add a fake amendment hash
	fakeAmendment := [32]byte{1, 2, 3, 4}
	cfg.Amendments = [][32]byte{fakeAmendment}

	genesis, err := Create(cfg)
	if err != nil {
		t.Fatalf("Create genesis with amendments failed: %v", err)
	}

	// Genesis should still be valid
	if genesis.Header.LedgerIndex != GenesisLedgerSequence {
		t.Errorf("Genesis ledger sequence mismatch: got %d, expected %d",
			genesis.Header.LedgerIndex, GenesisLedgerSequence)
	}

	t.Logf("Genesis with amendments created successfully")
}

func TestCreateGenesisLedgerCanonicalizesAmendments(t *testing.T) {
	t.Parallel()
	a := [32]byte{1}
	b := [32]byte{2}
	canonical := DefaultConfig()
	canonical.Amendments = [][32]byte{a, b}
	want, err := Create(canonical)
	if err != nil {
		t.Fatalf("Create canonical genesis: %v", err)
	}

	unsorted := canonical
	unsorted.Amendments = [][32]byte{b, a, b}
	got, err := Create(unsorted)
	if err != nil {
		t.Fatalf("Create unsorted genesis: %v", err)
	}
	if got.Header.Hash != want.Header.Hash {
		t.Fatalf("canonical genesis hash = %x, want %x", got.Header.Hash, want.Header.Hash)
	}
}

func TestCreateGenesisLedgerRejectsSupplyAboveProtocolMaximum(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.TotalXRP = uint64(drops.MaxDrops) + 1
	if _, err := Create(cfg); err == nil {
		t.Fatal("expected error for genesis supply above protocol maximum")
	}
}

func TestCreateGenesisLedgerLegacyFees(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Fees:       StandardFees(),
		Amendments: nil,
	}

	genesis, err := Create(cfg)
	if err != nil {
		t.Fatalf("Create genesis with legacy fees failed: %v", err)
	}

	if genesis.Header.Drops != InitialXRP {
		t.Errorf("Genesis XRP mismatch: got %d, expected %d",
			genesis.Header.Drops, InitialXRP)
	}

	t.Logf("Genesis with legacy fees created successfully")
}

func TestCreateGenesisLedgerModernFees(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Fees:       StandardFees(),
		Amendments: [][32]byte{amendment.FeatureXRPFees},
	}

	genesis, err := Create(cfg)
	if err != nil {
		t.Fatalf("Create genesis with modern fees failed: %v", err)
	}

	if genesis.Header.Drops != InitialXRP {
		t.Errorf("Genesis XRP mismatch: got %d, expected %d",
			genesis.Header.Drops, InitialXRP)
	}

	// Hash should differ from legacy format genesis
	legacyCfg := Config{
		Fees:       StandardFees(),
		Amendments: nil,
	}
	legacyGenesis, err := Create(legacyCfg)
	if err != nil {
		t.Fatalf("Create genesis with legacy fees failed: %v", err)
	}

	if genesis.Header.Hash == legacyGenesis.Header.Hash {
		t.Error("Modern fees genesis should produce different hash than legacy fees genesis")
	}

	t.Logf("Genesis with modern fees created successfully")
}

func TestCreateGenesisLedgerPersistsSmartEscrowFees(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		fees drops.SmartEscrowFees
	}{
		{
			name: "configured",
			fees: drops.SmartEscrowFees{GasLimit: 1234, BytecodeSizeLimit: 5678, GasPrice: 9},
		},
		{name: "explicit zero limits", fees: drops.SmartEscrowFees{GasPrice: 1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{
				Fees: DefaultFees{
					BaseFee:          10,
					ReserveBase:      drops.DropsPerXRP * 10,
					ReserveIncrement: drops.DropsPerXRP * 2,
					SmartEscrow:      test.fees,
					SmartEscrowSet:   true,
				},
				Amendments: [][32]byte{amendment.FeatureSmartEscrow},
			}
			genesis, err := Create(cfg)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			item, found, err := genesis.StateMap.Get(keylet.Fees().Key)
			if err != nil || !found {
				t.Fatalf("read FeeSettings = (%v, %v), want present entry", found, err)
			}
			settings, err := state.ParseFeeSettings(item.Data())
			if err != nil {
				t.Fatalf("parse FeeSettings: %v", err)
			}
			if !settings.HasSmartEscrowFees() {
				t.Fatal("FeeSettings omitted SmartEscrow fields")
			}
			got := settings.ApplyTo(drops.DefaultFees()).SmartEscrow
			if got != test.fees {
				t.Fatalf("SmartEscrow fees = %+v, want %+v", got, test.fees)
			}
		})
	}
}

func TestCreateRejectsInvalidFeeSettings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		modern    bool
		fees      DefaultFees
		wantField string
	}{
		{"legacy negative BaseFee", false, DefaultFees{BaseFee: -1}, "BaseFee"},
		{"modern negative ReserveBase", true, DefaultFees{ReserveBase: -1}, "ReserveBase"},
		{"legacy BaseFee above MaxDrops", false, DefaultFees{BaseFee: drops.MaxDrops + 1}, "BaseFee"},
		{"modern ReserveIncrement above MaxDrops", true, DefaultFees{ReserveIncrement: drops.MaxDrops + 1}, "ReserveIncrement"},
		{"legacy ReserveBase above UInt32", false, DefaultFees{ReserveBase: math.MaxUint32 + 1}, "ReserveBase"},
		{"legacy ReserveIncrement above UInt32", false, DefaultFees{ReserveIncrement: math.MaxUint32 + 1}, "ReserveIncrement"},
		{"SmartEscrow zero GasPrice", false, DefaultFees{SmartEscrow: drops.SmartEscrowFees{GasPrice: 0}, SmartEscrowSet: true}, "GasPrice"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{Fees: test.fees}
			if test.modern {
				cfg.Amendments = [][32]byte{amendment.FeatureXRPFees}
			}
			if strings.HasPrefix(test.name, "SmartEscrow") {
				cfg.Amendments = [][32]byte{amendment.FeatureSmartEscrow}
			}
			ledger, err := Create(cfg)
			if err == nil || ledger != nil {
				t.Fatalf("Create = (%v, %v), want nil ledger and error", ledger, err)
			}
			if !strings.Contains(err.Error(), test.wantField) {
				t.Fatalf("Create error = %q, want substring %q", err, test.wantField)
			}
		})
	}
}

func TestCreatePreservesFeeSettingsBoundaries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		modern bool
		fees   DefaultFees
	}{
		{
			name: "legacy zero",
		},
		{
			name: "legacy maxima",
			fees: DefaultFees{
				BaseFee:          drops.MaxDrops,
				ReserveBase:      math.MaxUint32,
				ReserveIncrement: math.MaxUint32,
			},
		},
		{
			name:   "modern zero",
			modern: true,
		},
		{
			name:   "modern maxima",
			modern: true,
			fees: DefaultFees{
				BaseFee:          drops.MaxDrops,
				ReserveBase:      drops.MaxDrops,
				ReserveIncrement: drops.MaxDrops,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{Fees: test.fees}
			if test.modern {
				cfg.Amendments = [][32]byte{amendment.FeatureXRPFees}
			}
			ledger, err := Create(cfg)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			item, found, err := ledger.StateMap.Get(keylet.Fees().Key)
			if err != nil || !found {
				t.Fatalf("read FeeSettings = (%v, %v), want present entry", found, err)
			}
			fees, err := state.ParseFeeSettings(item.Data())
			if err != nil {
				t.Fatalf("parse FeeSettings: %v", err)
			}
			if fees.IsUsingModernFees() != test.modern {
				t.Fatalf("modern format = %v, want %v", fees.IsUsingModernFees(), test.modern)
			}
			if got := [3]drops.XRPAmount{fees.GetBaseFee(), fees.GetReserveBase(), fees.GetReserveIncrement()}; got != [3]drops.XRPAmount{
				test.fees.BaseFee, test.fees.ReserveBase, test.fees.ReserveIncrement,
			} {
				t.Fatalf("fee amounts = %v, want %v", got, test.fees)
			}
		})
	}
}

func TestStandardFees(t *testing.T) {
	t.Parallel()
	fees := StandardFees()

	expectedBaseFee := drops.NewXRPAmount(10)
	expectedReserveBase := drops.DropsPerXRP * 10
	expectedReserveIncrement := drops.DropsPerXRP * 2

	if fees.BaseFee != expectedBaseFee {
		t.Errorf("Base fee mismatch: got %d, expected %d", fees.BaseFee, expectedBaseFee)
	}

	if fees.ReserveBase != expectedReserveBase {
		t.Errorf("Reserve base mismatch: got %d, expected %d", fees.ReserveBase, expectedReserveBase)
	}

	if fees.ReserveIncrement != expectedReserveIncrement {
		t.Errorf("Reserve increment mismatch: got %d, expected %d",
			fees.ReserveIncrement, expectedReserveIncrement)
	}
}

// TestFeeSettingsRoundTrip verifies that FeeSettings round-trip correctly
// through genesis creation, binary codec, SHAMap, and state.ParseFeeSettings.
// This test is critical for understanding the AccountDelete conformance fixture
// behavior where CalculateBaseFee reads fees from the ledger SLE.
func TestFeeSettingsRoundTrip(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Fees.ReserveBase = drops.DropsPerXRP * 200
	cfg.Fees.ReserveIncrement = drops.DropsPerXRP * 50 // 50 XRP = 50_000_000 drops

	genesis, err := Create(cfg)
	if err != nil {
		t.Fatalf("Create genesis failed: %v", err)
	}

	// Read the FeeSettings SLE from the state map
	k := keylet.Fees()
	item, found, err := genesis.StateMap.Get(k.Key)
	if err != nil {
		t.Fatalf("Failed to get FeeSettings from state map: %v", err)
	}
	if !found {
		t.Fatal("FeeSettings not found in genesis state map")
	}

	data := item.Data()
	t.Logf("FeeSettings SLE bytes (%d): %x", len(data), data)

	// Parse the FeeSettings
	feeSettings, err := state.ParseFeeSettings(data)
	if err != nil {
		t.Fatalf("Failed to parse FeeSettings: %v", err)
	}

	t.Logf("Parsed FeeSettings:")
	t.Logf("  BaseFeeDrops: %d", feeSettings.BaseFeeDrops)
	t.Logf("  ReserveBaseDrops: %d", feeSettings.ReserveBaseDrops)
	t.Logf("  ReserveIncrementDrops: %d", feeSettings.ReserveIncrementDrops)
	t.Logf("  BaseFee (legacy): %d", feeSettings.BaseFee)
	t.Logf("  ReserveBase (legacy): %d", feeSettings.ReserveBase)
	t.Logf("  ReserveIncrement (legacy): %d", feeSettings.ReserveIncrement)

	gotBaseFee := feeSettings.GetBaseFee()
	gotReserveBase := feeSettings.GetReserveBase()
	gotReserveIncrement := feeSettings.GetReserveIncrement()

	t.Logf("  GetBaseFee(): %d", gotBaseFee)
	t.Logf("  GetReserveBase(): %d", gotReserveBase)
	t.Logf("  GetReserveIncrement(): %d", gotReserveIncrement)

	if gotBaseFee != 10 {
		t.Errorf("GetBaseFee() = %d, want 10", gotBaseFee)
	}
	if gotReserveBase != 200_000_000 {
		t.Errorf("GetReserveBase() = %d, want 200000000", gotReserveBase)
	}
	if gotReserveIncrement != 50_000_000 {
		t.Errorf("GetReserveIncrement() = %d, want 50000000", gotReserveIncrement)
	}
}

func TestCalculateLedgerHash(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	genesis, err := Create(cfg)
	if err != nil {
		t.Fatalf("Create genesis failed: %v", err)
	}

	// Recalculate hash
	recalculatedHash := CalculateLedgerHash(genesis.Header)

	if recalculatedHash != genesis.Header.Hash {
		t.Errorf("Recalculated hash mismatch: got %x, expected %x",
			recalculatedHash, genesis.Header.Hash)
	}
}

func TestHasXRPFeesAmendment(t *testing.T) {
	t.Parallel()

	if hasXRPFeesAmendment(nil) {
		t.Error("Expected false for nil amendments")
	}

	// Empty amendments → false
	if hasXRPFeesAmendment([][32]byte{}) {
		t.Error("Expected false for empty amendments")
	}

	// Unrelated amendment → false
	fakeAmendment := [32]byte{1, 2, 3}
	if hasXRPFeesAmendment([][32]byte{fakeAmendment}) {
		t.Error("Expected false for unrelated amendment")
	}

	// XRPFees present → true
	if !hasXRPFeesAmendment([][32]byte{amendment.FeatureXRPFees}) {
		t.Error("Expected true when XRPFees amendment is present")
	}

	// XRPFees among others → true
	amendments := [][32]byte{fakeAmendment, amendment.FeatureXRPFees, {9, 8, 7}}
	if !hasXRPFeesAmendment(amendments) {
		t.Error("Expected true when XRPFees is among multiple amendments")
	}
}

// TestGenesisHashConformance verifies that the genesis hash matches what rippled
// would produce for the same configuration. This catches serialization regressions.
//
// DefaultConfig() includes all VoteDefaultYes amendments, matching rippled's
// genesis behaviour of enabling non-vetoed amendments.
func TestGenesisHashConformance(t *testing.T) {
	t.Parallel()
	t.Run("StandardDefaults_WithAmendments", func(t *testing.T) {
		// Standard genesis: default amendments, standard fees (10 drops, 10 XRP reserve, 2 XRP increment)
		cfg := DefaultConfig()
		gen, err := Create(cfg)
		if err != nil {
			t.Fatalf("genesis creation failed: %v", err)
		}

		// Legacy fees and the default-yes fixes: fixCleanup3_1_3,
		// fixRemoveNFTokenAutoTrustLine, and fixBatchV1_2.
		expectedAccountHash := "68145f7decd25b8469f96df2e8a683cd8cbd0256a0c442c87b0dac662852c9c8"
		expectedLedgerHash := "b87455face3b2712350a1030da0adb4511c00b9d7235460fe0e859f798992ff1"

		gotAccountHash := hex.EncodeToString(gen.Header.AccountHash[:])
		gotLedgerHash := hex.EncodeToString(gen.Header.Hash[:])

		if gotAccountHash != expectedAccountHash {
			t.Errorf("AccountHash mismatch:\n  got:  %s\n  want: %s", gotAccountHash, expectedAccountHash)
		}
		if gotLedgerHash != expectedLedgerHash {
			t.Errorf("LedgerHash mismatch:\n  got:  %s\n  want: %s", gotLedgerHash, expectedLedgerHash)
		}
	})

	t.Run("NoAmendments", func(t *testing.T) {
		// Explicit no-amendments config for regression testing
		cfg := DefaultConfig()
		cfg.Amendments = nil

		gen, err := Create(cfg)
		if err != nil {
			t.Fatalf("genesis creation failed: %v", err)
		}

		// Verified hashes for standard genesis with NO amendments (legacy fees)
		expectedAccountHash := "ec2f822edfbc6f2f4de5aa7c8aff128f27db2c194315fd727445a4967dafd018"
		expectedLedgerHash := "b06f8e90df67b6a383e692a12963425b0e5fa6fbf0704370c137fce71d88a2d8"

		gotAccountHash := hex.EncodeToString(gen.Header.AccountHash[:])
		gotLedgerHash := hex.EncodeToString(gen.Header.Hash[:])

		if gotAccountHash != expectedAccountHash {
			t.Errorf("AccountHash mismatch:\n  got:  %s\n  want: %s", gotAccountHash, expectedAccountHash)
		}
		if gotLedgerHash != expectedLedgerHash {
			t.Errorf("LedgerHash mismatch:\n  got:  %s\n  want: %s", gotLedgerHash, expectedLedgerHash)
		}
	})
}
