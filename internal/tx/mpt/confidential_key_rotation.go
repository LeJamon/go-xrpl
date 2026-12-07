package mpt

import (
	"bytes"
	"math/bits"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/crypto/mptcrypto"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/ledger/entry"
)

const (
	tfHolderKeyRotation uint32 = 0x00010000
	tfHolderKeyRecovery uint32 = 0x00020000
	tfCancelRecovery    uint32 = 0x00040000
	holderKeyModes             = tfHolderKeyRotation | tfHolderKeyRecovery | tfCancelRecovery
)

type ConfidentialMPTMirrorUpdate struct {
	tx.BaseTx
	MPTokenIssuanceID      string  `json:"MPTokenIssuanceID" xrpl:"MPTokenIssuanceID"`
	Holder                 *string `json:"Holder,omitempty" xrpl:"Holder,omitempty"`
	IssuerEncryptedAmount  *string `json:"IssuerEncryptedAmount,omitempty" xrpl:"IssuerEncryptedAmount,omitempty"`
	AuditorEncryptedAmount *string `json:"AuditorEncryptedAmount,omitempty" xrpl:"AuditorEncryptedAmount,omitempty"`
	ZKProof                string  `json:"ZKProof" xrpl:"ZKProof"`
}

func (c *ConfidentialMPTMirrorUpdate) TxType() tx.Type                  { return tx.TypeConfidentialMPTMirrorUpdate }
func (c *ConfidentialMPTMirrorUpdate) Flatten() (map[string]any, error) { return tx.ReflectFlatten(c) }
func (c *ConfidentialMPTMirrorUpdate) RequiredAmendments() [][32]byte {
	return [][32]byte{amendment.FeatureConfidentialMPTKeyRotation, amendment.FeatureConfidentialTransfer}
}
func (c *ConfidentialMPTMirrorUpdate) GetFlagsMask(*amendment.Rules) uint32 {
	return tx.TfUniversalMask
}

type ConfidentialMPTHolderKeyUpdate struct {
	tx.BaseTx
	MPTokenIssuanceID           string  `json:"MPTokenIssuanceID" xrpl:"MPTokenIssuanceID"`
	HolderEncryptionKey         *string `json:"HolderEncryptionKey,omitempty" xrpl:"HolderEncryptionKey,omitempty"`
	ConfidentialBalanceSpending *string `json:"ConfidentialBalanceSpending,omitempty" xrpl:"ConfidentialBalanceSpending,omitempty"`
	ConfidentialBalanceInbox    *string `json:"ConfidentialBalanceInbox,omitempty" xrpl:"ConfidentialBalanceInbox,omitempty"`
	ZKProof                     *string `json:"ZKProof,omitempty" xrpl:"ZKProof,omitempty"`
}

func (c *ConfidentialMPTHolderKeyUpdate) TxType() tx.Type {
	return tx.TypeConfidentialMPTHolderKeyUpdate
}
func (c *ConfidentialMPTHolderKeyUpdate) Flatten() (map[string]any, error) {
	return tx.ReflectFlatten(c)
}
func (c *ConfidentialMPTHolderKeyUpdate) RequiredAmendments() [][32]byte {
	return [][32]byte{amendment.FeatureConfidentialMPTKeyRotation, amendment.FeatureConfidentialTransfer}
}
func (c *ConfidentialMPTHolderKeyUpdate) GetFlagsMask(*amendment.Rules) uint32 {
	return tx.TfUniversalMask &^ holderKeyModes
}

func (c *ConfidentialMPTMirrorUpdate) Validate() error {
	if err := c.BaseTx.Validate(); err != nil {
		return err
	}
	id, ok := parseConfidentialID(c.MPTokenIssuanceID)
	if !ok {
		return ter.Errorf(ter.TemINVALID, "invalid MPTokenIssuanceID")
	}
	if (c.Holder != nil) != confidentialIssuerIsAccount(id, c.Account) || (c.Holder != nil && *c.Holder == c.Account) {
		return ter.Errorf(ter.TemMALFORMED, "invalid mirror owner")
	}
	if c.IssuerEncryptedAmount == nil && c.AuditorEncryptedAmount == nil {
		return ter.Errorf(ter.TemMALFORMED, "missing encrypted amount")
	}
	issuer, auditor, err := rotationCiphertexts(c.IssuerEncryptedAmount, c.AuditorEncryptedAmount)
	if err != nil {
		return err
	}
	if _, ok := decodeConfidentialField(c.ZKProof, 128); !ok {
		return ter.Errorf(ter.TemMALFORMED, "invalid equality proof length")
	}
	return checkRotationCiphertexts(issuer, auditor)
}

func rotationCiphertexts(first, second *string) ([]byte, []byte, error) {
	var ciphertexts [2][]byte
	for i, field := range []*string{first, second} {
		if field != nil {
			var ok bool
			ciphertexts[i], ok = decodeConfidentialField(*field, mptcrypto.CiphertextSize)
			if !ok {
				return nil, nil, ter.Errorf(ter.TemBAD_CIPHERTEXT, "invalid ciphertext length")
			}
		}
	}
	return ciphertexts[0], ciphertexts[1], nil
}

func checkRotationCiphertexts(first, second []byte) error {
	if (first != nil && !mptcrypto.ValidCiphertext(first)) || (second != nil && !mptcrypto.ValidCiphertext(second)) {
		return ter.Errorf(ter.TemBAD_CIPHERTEXT, "invalid ciphertext")
	}
	return nil
}

func (c *ConfidentialMPTHolderKeyUpdate) Validate() error {
	if err := c.BaseTx.Validate(); err != nil {
		return err
	}
	mode := c.GetFlags() & holderKeyModes
	if bits.OnesCount32(mode) != 1 {
		return ter.Errorf(ter.TemINVALID_FLAG, "exactly one holder key mode required")
	}
	id, ok := parseConfidentialID(c.MPTokenIssuanceID)
	if !ok {
		return ter.Errorf(ter.TemINVALID, "invalid MPTokenIssuanceID")
	}
	if confidentialIssuerIsAccount(id, c.Account) {
		return ter.Errorf(ter.TemMALFORMED, "issuer cannot update a holder key")
	}
	if mode == tfCancelRecovery {
		if c.HolderEncryptionKey != nil || c.ZKProof != nil || c.ConfidentialBalanceSpending != nil || c.ConfidentialBalanceInbox != nil {
			return ter.Errorf(ter.TemMALFORMED, "unexpected recovery cancellation fields")
		}
		return nil
	}
	rotate := mode == tfHolderKeyRotation
	if c.HolderEncryptionKey == nil || c.ZKProof == nil || (c.ConfidentialBalanceSpending != nil) != rotate || (c.ConfidentialBalanceInbox != nil) != rotate {
		return ter.Errorf(ter.TemMALFORMED, "invalid fields for holder key mode")
	}
	spending, inbox, err := rotationCiphertexts(c.ConfidentialBalanceSpending, c.ConfidentialBalanceInbox)
	if err != nil {
		return err
	}
	key, ok := decodeConfidentialField(*c.HolderEncryptionKey, mptcrypto.PublicKeySize)
	if !ok || !mptcrypto.ValidPublicKey(key) {
		return ter.Errorf(ter.TemMALFORMED, "invalid HolderEncryptionKey")
	}
	return checkRotationCiphertexts(spending, inbox)
}

func (c *ConfidentialMPTHolderKeyUpdate) Preclaim(view tx.ReadOnlyLedgerView, _ tx.EngineConfig) ter.Result {
	id, _ := parseConfidentialID(c.MPTokenIssuanceID)
	issuance, _, account, result := readConfidentialIssuance(view, id, c.Account)
	if result != ter.TesSUCCESS {
		return result
	}
	if issuance.Flags&entry.LsfMPTCanHoldConfidentialBalance == 0 {
		return ter.TecNO_PERMISSION
	}
	token, _, result := readConfidentialHolding(view, id, account)
	if result != ter.TesSUCCESS {
		return result
	}
	if len(token.HolderEncryptionKey) == 0 || len(token.ConfidentialBalanceSpending) == 0 || len(token.ConfidentialBalanceInbox) == 0 {
		return ter.TecNO_PERMISSION
	}
	if c.GetFlags()&tfCancelRecovery != 0 {
		if len(token.RecoveryKey) == 0 {
			return ter.TecNO_PERMISSION
		}
		return ter.TesSUCCESS
	}
	if c.HolderEncryptionKey != nil {
		key, _ := decodeConfidentialField(*c.HolderEncryptionKey, mptcrypto.PublicKeySize)
		if bytes.Equal(key, token.HolderEncryptionKey) {
			return ter.TecDUPLICATE
		}
	}
	if c.GetFlags()&tfHolderKeyRecovery != 0 && len(token.RecoveryKey) != 0 {
		return ter.TecNO_PERMISSION
	}
	// Rippled 3.5.0 accepts holder rotation and recovery without checking the proof.
	// We reject both until we can verify the proof. The amendment is disabled by default.
	return ter.TecBAD_PROOF
}

func (c *ConfidentialMPTHolderKeyUpdate) Apply(ctx *tx.ApplyContext) ter.Result {
	if c.GetFlags()&holderKeyModes != tfCancelRecovery {
		return ter.TecBAD_PROOF
	}
	id, _ := parseConfidentialID(c.MPTokenIssuanceID)
	token, k, result := readConfidentialHolding(ctx.View, id, ctx.AccountID)
	if result != ter.TesSUCCESS {
		return ter.TecINTERNAL
	}
	token.RecoveryKey = nil
	data, err := state.SerializeMPToken(token)
	if err != nil || ctx.View.Update(k, data) != nil {
		return ter.TefINTERNAL
	}
	return ter.TesSUCCESS
}

func (c *ConfidentialMPTMirrorUpdate) Preclaim(view tx.ReadOnlyLedgerView, _ tx.EngineConfig) ter.Result {
	id, _ := parseConfidentialID(c.MPTokenIssuanceID)
	issuance, _, holder, result := readConfidentialIssuance(view, id, c.Account)
	if result != ter.TesSUCCESS {
		return result
	}
	if issuance.Flags&entry.LsfMPTCanHoldConfidentialBalance == 0 || len(issuance.IssuerEncryptionKey) == 0 {
		return ter.TecNO_PERMISSION
	}
	if c.Holder != nil {
		var err error
		holder, err = state.DecodeAccountID(*c.Holder)
		if err != nil {
			return ter.TemMALFORMED
		}
		if exists, _ := view.Exists(keylet.Account(holder)); !exists {
			return ter.TecNO_TARGET
		}
	}
	token, _, result := readConfidentialHolding(view, id, holder)
	if result != ter.TesSUCCESS {
		return result
	}
	if len(token.IssuerEncryptedBalance) == 0 {
		return ter.TecNO_PERMISSION
	}
	issuerCurrent := issuerMirrorCurrent(issuance, token)
	if c.IssuerEncryptedAmount != nil && issuerCurrent {
		return ter.TecNO_PERMISSION
	}
	if c.AuditorEncryptedAmount != nil && (auditorMirrorCurrent(issuance, token) || (c.Holder != nil && c.IssuerEncryptedAmount == nil && !issuerCurrent)) {
		return ter.TecNO_PERMISSION
	}
	if c.Holder == nil {
		if len(token.HolderEncryptionKey) == 0 || len(token.ConfidentialBalanceSpending) == 0 {
			return ter.TefINTERNAL
		}
		zero, ok := mptcrypto.CanonicalZero(token.HolderEncryptionKey, holder, id)
		if !ok {
			return ter.TefINTERNAL
		}
		if !bytes.Equal(zero, token.ConfidentialBalanceInbox) {
			return ter.TecNO_PERMISSION
		}
	}
	// Rippled 3.5.0 also skips the mirror equality proof. We reject replacement
	// until we can verify that the new ciphertext encrypts the same balance.
	return ter.TecBAD_PROOF
}

func (c *ConfidentialMPTMirrorUpdate) Apply(*tx.ApplyContext) ter.Result { return ter.TecBAD_PROOF }

func rotationEnabled(rules *amendment.Rules) bool {
	return rules != nil && rules.Enabled(amendment.FeatureConfidentialMPTKeyRotation)
}

func keyEpoch(value *uint32) uint32 {
	if value == nil {
		return 0
	}
	return *value
}

func issuerMirrorCurrent(i *state.MPTokenIssuanceData, t *state.MPTokenData) bool {
	return len(t.IssuerEncryptedBalance) != 0 && keyEpoch(i.IssuerKeyEpoch) == keyEpoch(t.IssuerKeyMirrorEpoch)
}
func auditorMirrorCurrent(i *state.MPTokenIssuanceData, t *state.MPTokenData) bool {
	return len(i.AuditorEncryptionKey) == 0 || (len(t.AuditorEncryptedBalance) != 0 && keyEpoch(i.AuditorKeyEpoch) == keyEpoch(t.AuditorKeyMirrorEpoch))
}
func mirrorsCurrent(i *state.MPTokenIssuanceData, t *state.MPTokenData) bool {
	return issuerMirrorCurrent(i, t) && auditorMirrorCurrent(i, t)
}
func setMirrorsCurrent(i *state.MPTokenIssuanceData, t *state.MPTokenData) {
	if epoch := keyEpoch(i.IssuerKeyEpoch); epoch != 0 {
		t.IssuerKeyMirrorEpoch = new(epoch)
		t.IssuerMirrorEncryptionKey = i.IssuerEncryptionKey
	}
	if epoch := keyEpoch(i.AuditorKeyEpoch); epoch != 0 && len(t.AuditorEncryptedBalance) != 0 {
		t.AuditorKeyMirrorEpoch = new(epoch)
	}
}
