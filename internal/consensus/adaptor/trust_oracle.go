package adaptor

import (
	"bytes"
	"math"
	"slices"
	"sort"

	"github.com/LeJamon/go-xrpl/amendment"
	"github.com/LeJamon/go-xrpl/drops"
	"github.com/LeJamon/go-xrpl/internal/consensus"
	"github.com/LeJamon/go-xrpl/internal/consensus/amendmentvote"
	"github.com/LeJamon/go-xrpl/internal/feetrack"
	"github.com/LeJamon/go-xrpl/internal/ledger"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/tx/pseudo"
	"github.com/LeJamon/go-xrpl/keylet"
	"github.com/LeJamon/go-xrpl/version"
)

func (a *Adaptor) IsValidator() bool {
	return a.identity != nil && a.withCurrentSigningKey(func() {}) && !a.replayBlocked()
}

func (a *Adaptor) withCurrentSigningKey(fn func()) bool {
	if a.validatorManifests == nil {
		fn()
		return true
	}
	id := a.identity
	if id.Manifest == nil {
		return a.validatorManifests.WithMasterKey(id.MasterKey, fn)
	}
	return a.validatorManifests.WithCurrent(id.MasterKey, id.SigningKey, id.Manifest.Sequence(), fn)
}

func (a *Adaptor) withValidatorIdentity(fn func() error) error {
	if a.identity == nil {
		return errNoValidatorKey
	}
	var err error
	if !a.withCurrentSigningKey(func() { err = a.withValidatorDuty(fn) }) {
		return errValidatorManifestInactive
	}
	return err
}

func (a *Adaptor) GetValidatorKey() (consensus.NodeID, error) {
	if a.identity == nil {
		return consensus.NodeID{}, errNoValidatorKey
	}
	return a.identity.NodeID, nil
}

// GetValidatorSigningKey returns the validator's 33-byte signing pubkey
// (ephemeral in token mode, master in seed-only mode) for validator_info /
// server_info. The 20-byte NodeID from GetValidatorKey must NOT be used here.
func (a *Adaptor) GetValidatorSigningKey() ([33]byte, error) {
	if a.identity == nil {
		return [33]byte{}, errNoValidatorKey
	}
	return a.identity.SigningKey, nil
}

func (a *Adaptor) SignProposal(proposal *consensus.Proposal) error {
	return a.withValidatorIdentity(func() error {
		return a.identity.SignProposal(proposal)
	})
}

func (a *Adaptor) SignValidation(validation *consensus.Validation) error {
	return a.withValidatorIdentity(func() error {
		return a.identity.SignValidation(validation)
	})
}

func (a *Adaptor) VerifyProposal(proposal *consensus.Proposal) error {
	return verifyProposal(proposal)
}

func (a *Adaptor) VerifyValidation(validation *consensus.Validation) error {
	return verifyValidation(validation)
}

func (a *Adaptor) IsTrusted(node consensus.NodeID) bool {
	a.trustUpdateMu.Lock()
	defer a.trustUpdateMu.Unlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.trustedSet[node]
	return ok
}

// IsListed implements consensus.ListedOracle: a configured or
// publisher-listed validator, trusted or not.
func (a *Adaptor) IsListed(node consensus.NodeID) bool {
	if a.listedFn != nil && a.listedFn(node) {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.listedSet[node]
	return ok
}

// RelayUntrustedValidations implements consensus.ValidationRelayPolicy:
// true under the default [relay_validations] "all" stance.
func (a *Adaptor) RelayUntrustedValidations() bool {
	return a.relayValidations == RelayValidationsAll
}

// DropUntrustedValidations reports the "drop_untrusted" stance; the router
// then sheds untrusted validations before signature verification.
func (a *Adaptor) DropUntrustedValidations() bool {
	return a.relayValidations == RelayValidationsDropUntrusted
}

// RelayUntrustedProposals implements consensus.ProposalRelayPolicy. A true
// result only permits verified gossip forwarding; the consensus engine still
// excludes the proposal from local state because its signer is untrusted.
func (a *Adaptor) RelayUntrustedProposals() bool {
	return a.relayProposals == RelayProposalsAll
}

// DropUntrustedProposals reports the "drop_untrusted" stance; the router
// sheds untrusted proposals before signature verification.
func (a *Adaptor) DropUntrustedProposals() bool {
	return a.relayProposals == RelayProposalsDropUntrusted
}

func (a *Adaptor) OnTrustChanged(fn func([]consensus.NodeID, int)) {
	a.trustTransitionMu.Lock()
	defer a.trustTransitionMu.Unlock()

	a.trustUpdateMu.Lock()
	a.mu.Lock()
	a.onTrustChanged = fn
	a.mu.Unlock()
	a.trustUpdateMu.Unlock()

	if fn != nil {
		trusted, quorum := a.trustedValidatorsAndQuorum()
		fn(trusted, quorum)
	}
}

// OnTrustSettled registers a callback for the point after a trust transition
// callback has returned and the transition gate has reopened. If registration
// observes an already-settled snapshot, it invokes the callback once so a
// concurrent reload cannot leave stored evidence unexamined.
func (a *Adaptor) OnTrustSettled(fn func()) {
	a.trustTransitionMu.Lock()
	a.trustUpdateMu.Lock()
	a.mu.Lock()
	a.onTrustSettled = fn
	a.mu.Unlock()
	a.trustUpdateMu.Unlock()
	settled := fn != nil && !a.trustTransitioning.Load()
	a.trustTransitionMu.Unlock()
	if settled {
		fn()
	}
}

// OnValidationConfigChanged registers the callback fired after validated-ledger
// advancement changes the negative-UNL source.
func (a *Adaptor) OnValidationConfigChanged(fn func()) {
	a.mu.Lock()
	a.onValidationConfigChanged = fn
	a.mu.Unlock()
}

func (a *Adaptor) GetTrustedValidators() []consensus.NodeID {
	a.trustUpdateMu.Lock()
	defer a.trustUpdateMu.Unlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]consensus.NodeID(nil), a.trustedValidators...)
}

// GetTrustedValidatorsAndQuorum returns an internally consistent snapshot.
func (a *Adaptor) GetTrustedValidatorsAndQuorum() ([]consensus.NodeID, int) {
	a.trustUpdateMu.Lock()
	defer a.trustUpdateMu.Unlock()
	return a.trustedValidatorsAndQuorum()
}

// GetValidationConfig returns one consistent finality configuration snapshot.
func (a *Adaptor) GetValidationConfig() ([]consensus.NodeID, int, []consensus.NodeID) {
	a.trustUpdateMu.Lock()
	defer a.trustUpdateMu.Unlock()
	return a.validationConfig()
}

func (a *Adaptor) GetTrustedMasterKeys() [][33]byte {
	a.trustUpdateMu.Lock()
	defer a.trustUpdateMu.Unlock()

	a.mu.Lock()
	defer a.mu.Unlock()
	result := make([][33]byte, len(a.trustedMasterKeys))
	copy(result, a.trustedMasterKeys)
	return result
}

// GetListedAndTrustedMasterKeys reads both sets at the same point in a reload.
// The publisher snapshot also includes keys below the trust threshold.
func (a *Adaptor) GetListedAndTrustedMasterKeys() (listed, trusted [][33]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	listed = slices.Clone(a.listedMasterKeys)
	if a.publisherListings != nil {
		listed = append(listed, a.publisherListings()...)
	}
	return listed, slices.Clone(a.trustedMasterKeys)
}

// SetTrustedValidators atomically replaces the operator-trusted validator set.
// Validators whose master key is revoked stay listed but are not trusted.
//
// validators and masterKeys are index-aligned and MUST be the same length; a
// mismatch is logged at WARN and the longer slice truncated (defensive only).
// Pass (nil, nil) to clear the set (standalone transition). The single entry
// point for every UNL-change trigger. Concurrency-safe; copies its inputs.
func (a *Adaptor) SetTrustedValidators(validators []consensus.NodeID, masterKeys [][33]byte) {
	if len(validators) != len(masterKeys) && (len(validators) > 0 || len(masterKeys) > 0) {
		a.logger.Warn("SetTrustedValidators: validators / masterKeys length mismatch; truncating to shorter",
			"validators_count", len(validators),
			"master_keys_count", len(masterKeys),
		)
		n := min(len(masterKeys), len(validators))
		validators = validators[:n]
		masterKeys = masterKeys[:n]
	}

	a.trustTransitionMu.Lock()
	defer a.trustTransitionMu.Unlock()

	listedValidators := slices.Clone(validators)
	listedMasterKeys := slices.Clone(masterKeys)
	trustedValidators, trustedMasterKeys := withoutRevoked(a.validatorManifests, listedValidators, listedMasterKeys)
	a.publishTrustLocked(listedValidators, listedMasterKeys, trustedValidators, trustedMasterKeys)
}

// dropRevokedValidators republishes the trusted set when a revocation shrinks it.
func (a *Adaptor) dropRevokedValidators() {
	a.trustTransitionMu.Lock()
	defer a.trustTransitionMu.Unlock()

	a.mu.Lock()
	listedValidators, listedMasterKeys := a.listedValidators, a.listedMasterKeys
	trusted := len(a.trustedMasterKeys)
	a.mu.Unlock()
	filteredValidators, filteredMasterKeys := withoutRevoked(a.validatorManifests, listedValidators, listedMasterKeys)
	// Revocations are permanent, so an unchanged count means the same set.
	if len(filteredMasterKeys) != trusted {
		a.publishTrustLocked(listedValidators, listedMasterKeys, filteredValidators, filteredMasterKeys)
	}
}

// withoutRevoked copies the index-aligned slices without the revoked keys.
func withoutRevoked(manifests *manifest.Cache, validators []consensus.NodeID, masterKeys [][33]byte) ([]consensus.NodeID, [][33]byte) {
	if manifests == nil || len(masterKeys) != len(validators) {
		return slices.Clone(validators), slices.Clone(masterKeys)
	}
	kept := make([]consensus.NodeID, 0, len(validators))
	keptMasterKeys := make([][33]byte, 0, len(masterKeys))
	for i, masterKey := range masterKeys {
		if manifests.Revoked(masterKey) {
			continue
		}
		kept = append(kept, validators[i])
		keptMasterKeys = append(keptMasterKeys, masterKey)
	}
	return kept, keptMasterKeys
}

func nodeSet(nodes []consensus.NodeID) map[consensus.NodeID]struct{} {
	set := make(map[consensus.NodeID]struct{}, len(nodes))
	for _, n := range nodes {
		set[n] = struct{}{}
	}
	return set
}

// publishTrustLocked takes ownership of its inputs. Caller holds
// trustTransitionMu. Listed and trusted slices are installed as one snapshot
// so readers cannot observe a static-reload generation split.
func (a *Adaptor) publishTrustLocked(
	listedValidators []consensus.NodeID,
	listedMasterKeys [][33]byte,
	validators []consensus.NodeID,
	masterKeys [][33]byte,
) {
	newSet := nodeSet(validators)

	a.trustUpdateMu.Lock()
	a.trustTransitioning.Store(true)
	trustLocked := true
	defer func() {
		if trustLocked {
			a.trustUpdateMu.Unlock()
		}
		a.trustTransitioning.Store(false)
	}()

	negUNL := a.GetNegativeUNL()
	quorum := quorumForTrustedSet(newSet, len(validators), negUNL)
	if a.publisherQuorumUnavailable() {
		quorum = math.MaxInt
	}

	a.mu.Lock()
	a.listedValidators = listedValidators
	a.listedSet = nodeSet(listedValidators)
	a.listedMasterKeys = listedMasterKeys
	a.trustedValidators = validators
	a.trustedSet = newSet
	a.trustedMasterKeys = masterKeys
	a.unlRevoked.Store(len(listedMasterKeys) > 0 && len(masterKeys) == 0)
	onTrustChanged := a.onTrustChanged
	onTrustSettled := a.onTrustSettled
	a.mu.Unlock()

	// trustedVotes is assigned once in New and never reassigned, so the
	// unlocked read is safe (trustedVotes has its own mutex). Called after
	// releasing a.mu to avoid lock nesting.
	if a.trustedVotes != nil {
		a.trustedVotes.trustChanged(validators)
	}
	if a.IsUNLBlocked() && a.GetOperatingMode() > consensus.OpModeConnected {
		a.SetOperatingMode(consensus.OpModeConnected)
	}
	// The tracker callback may synchronously call back into adaptor trust
	// readers. Release trustUpdateMu before dispatching it; the outer
	// transition mutex keeps a later setter from publishing out of order, and
	// the transition bit stays set until the matching tracker snapshot has been
	// installed.
	a.trustUpdateMu.Unlock()
	trustLocked = false
	if onTrustChanged != nil {
		onTrustChanged(validators, quorum)
	}
	// The tracker callback is intentionally run while the transition gate is
	// closed. Recheck once the matching snapshot is installed and the gate is
	// open so evidence collected during the transition can be promoted.
	a.trustTransitioning.Store(false)
	if onTrustSettled != nil {
		onTrustSettled()
	}
}

// GetQuorum returns the current quorum requirement, recomputed on
// every call to account for negative-UNL changes:
// max(ceil(0.8 * (trusted - disabled)), ceil(0.6 * trusted)).
func (a *Adaptor) GetQuorum() int {
	_, quorum := a.GetTrustedValidatorsAndQuorum()
	return quorum
}

func (a *Adaptor) publisherQuorumUnavailable() bool {
	return a.quorumUnavailable != nil && a.quorumUnavailable()
}

// IsQuorumUnavailable implements consensus.TrustOracle. The transition bit
// keeps finality closed until the tracker has installed the matching pair.
func (a *Adaptor) IsQuorumUnavailable() bool {
	return a.trustTransitioning.Load() || a.publisherQuorumUnavailable()
}

func (a *Adaptor) trustedValidatorsAndQuorum() ([]consensus.NodeID, int) {
	trusted, quorum, _ := a.validationConfig()
	return trusted, quorum
}

func (a *Adaptor) validationConfig() ([]consensus.NodeID, int, []consensus.NodeID) {
	negUNL := a.GetNegativeUNL()
	unavailable := a.publisherQuorumUnavailable()

	a.mu.Lock()
	trusted := append([]consensus.NodeID(nil), a.trustedValidators...)
	trustedSet := a.trustedSet
	quorum := quorumForTrustedSet(trustedSet, len(trusted), negUNL)
	a.mu.Unlock()

	if unavailable {
		quorum = math.MaxInt
	}
	return trusted, quorum, negUNL
}

func quorumForTrustedSet(trustedSet map[consensus.NodeID]struct{}, trusted int, negUNL []consensus.NodeID) int {
	disabled := 0
	for _, id := range negUNL {
		if _, ok := trustedSet[id]; ok {
			disabled++
		}
	}
	return computeQuorum(trusted, disabled)
}

// The 60% floor applies even when every trusted validator is disabled.
func computeQuorum(trusted, disabled int) int {
	effective := trusted - disabled
	return max((effective*4+4)/5, (trusted*3+4)/5)
}

// disabledValidatorMasters reads the ltNEGATIVE_UNL SLE from the validated
// ledger and returns the 33-byte master pubkeys of disabled validators.
// Returns nil when there's no ledger service, no validated ledger, no SLE, or
// a malformed SLE (logged at warn, treated as empty). Bad entries are skipped.
func (a *Adaptor) disabledValidatorMasters() [][33]byte {
	l := a.validatedLedger()
	if l == nil {
		return nil
	}
	data, err := l.Read(keylet.NegativeUNL())
	if err != nil || len(data) == 0 {
		return nil
	}
	sle, err := pseudo.ParseNegativeUNLSLE(data)
	if err != nil {
		a.logger.Warn("failed to parse NegativeUNL SLE; treating as empty",
			"err", err,
			"seq", l.Sequence(),
		)
		return nil
	}
	if len(sle.DisabledValidators) == 0 {
		return nil
	}
	out := make([][33]byte, 0, len(sle.DisabledValidators))
	for _, dv := range sle.DisabledValidators {
		if len(dv.PublicKey) != 33 {
			continue
		}
		var master [33]byte
		copy(master[:], dv.PublicKey)
		out = append(out, master)
	}
	return out
}

// GetNegativeUNLMasters returns the 33-byte master pubkeys of disabled
// validators (raw, not the NodeIDs GetNegativeUNL returns). Used by the
// `validators` RPC.
func (a *Adaptor) GetNegativeUNLMasters() [][33]byte {
	return a.disabledValidatorMasters()
}

// GetNegativeUNL returns the NodeIDs of validators disabled on the validated
// ledger's ltNEGATIVE_UNL SLE. Returns nil when there's no ledger service, no
// validated ledger, no SLE, or a parse failure (logged at warn).
func (a *Adaptor) GetNegativeUNL() []consensus.NodeID {
	masters := a.disabledValidatorMasters()
	if masters == nil {
		return nil
	}
	// NegativeUNL stores 33-byte master keys; match against the 20-byte
	// calcNodeID(master) digest.
	out := make([]consensus.NodeID, 0, len(masters))
	for _, master := range masters {
		out = append(out, consensus.CalcNodeID(master))
	}
	return out
}

// GetCookie returns this adaptor's boot-lifetime cookie for emission
// via sfCookie on every outgoing validation.
func (a *Adaptor) GetCookie() uint64 {
	return a.cookie
}

func (a *Adaptor) GetServerVersion() uint64 {
	return version.EncodedServerVersion()
}

// GetLoadFee returns the local load_fee for outbound validations: the max of
// the local and cluster fee, or 0 ("omit") when that collapses to LoadBase.
func (a *Adaptor) GetLoadFee() uint32 {
	if a.ledgerService == nil {
		return 0
	}
	ft := a.ledgerService.FeeTrack()
	if ft == nil {
		return 0
	}
	fee := ft.LocalFee()
	if c := ft.ClusterFee(); c > fee {
		fee = c
	}
	if fee <= feetrack.LoadBase {
		return 0
	}
	return fee
}

// GetFeeVote returns the fee fields this validator should emit for ledger.
func (a *Adaptor) GetFeeVote(current consensus.Ledger) consensus.FeeVoteResult {
	result := consensus.FeeVoteResult{
		BaseFee:             a.feeVote.BaseFee,
		ReserveBase:         uint64(a.feeVote.ReserveBase),
		ReserveIncrement:    uint64(a.feeVote.ReserveIncrement),
		BaseFeeSet:          a.feeVote.BaseFeeSet,
		ReserveBaseSet:      a.feeVote.ReserveBaseSet,
		ReserveIncrementSet: a.feeVote.ReserveIncrementSet,
		PostXRPFees:         a.IsFeatureEnabled("XRPFees"),
	}

	wrapped, ok := current.(*LedgerWrapper)
	if !ok {
		return result
	}
	result.PostXRPFees = a.IsFeatureEnabledOnLedger(current, "XRPFees")

	fees := wrapped.Unwrap().Fees()
	if a.IsFeatureEnabledOnLedger(current, "SmartEscrow") {
		schedule := fees.EffectiveSmartEscrowFees()
		target := a.feeVote.SmartEscrow.WithDefaults()
		if target.GasLimit <= drops.MaxGasLimit && target.GasLimit != schedule.GasLimit {
			result.SmartEscrow.GasLimit = &target.GasLimit
		}
		if target.BytecodeSizeLimit <= drops.MaxBytecodeSizeLimit && target.BytecodeSizeLimit != schedule.BytecodeSizeLimit {
			result.SmartEscrow.BytecodeSizeLimit = &target.BytecodeSizeLimit
		}
		if target.GasPrice > 0 && target.GasPrice != schedule.GasPrice {
			result.SmartEscrow.GasPrice = &target.GasPrice
		}
	}
	result.BaseFeeSet = drops.XRPAmount(result.BaseFee) != fees.Base
	result.ReserveBaseSet = drops.XRPAmount(result.ReserveBase) != fees.Reserve
	result.ReserveIncrementSet = drops.XRPAmount(result.ReserveIncrement) != fees.Increment
	if !result.BaseFeeSet {
		result.BaseFee = 0
	}
	if !result.ReserveBaseSet {
		result.ReserveBase = 0
	}
	if !result.ReserveIncrementSet {
		result.ReserveIncrement = 0
	}
	return result
}

// currentAmendmentStances returns the validator's live per-amendment vote
// stances. With a live amendment table wired, stances are derived fresh from it
// (registry defaults, then operator veto → abstain, upvote → VoteUp) so changes
// take effect without restart; explicitly upvoted unsupported and unknown
// amendments are retained for flag-ledger processing. Otherwise the
// construction-time map is returned.
func (a *Adaptor) currentAmendmentStances() map[[32]byte]amendmentvote.Stance {
	if a.amendmentTable == nil {
		return a.amendmentStances
	}
	operatorVotes := a.amendmentTable.VoteSnapshot()
	stances := make(map[[32]byte]amendmentvote.Stance)
	for _, f := range amendment.AllFeatures() {
		switch {
		case f.Vote == amendment.VoteObsolete:
			stances[f.ID] = amendmentvote.VoteObsolete
		case operatorVotes.Vetoed[f.ID]:
			// vetoed → abstain (leave unset)
		case operatorVotes.UpVoted[f.ID]:
			stances[f.ID] = amendmentvote.VoteUp
		case f.Supported == amendment.SupportedYes && f.Vote == amendment.VoteDefaultYes && !f.Retired:
			stances[f.ID] = amendmentvote.VoteUp
		}
	}
	for id := range operatorVotes.UpVoted {
		if amendment.FeatureByID(id) != nil || operatorVotes.Vetoed[id] {
			continue
		}
		// Unknown amendments are tracked when an operator upvotes a persisted
		// or RPC-created table entry. They participate in flag-ledger state
		// changes but never in validation announcements.
		stances[id] = amendmentvote.VoteUp
	}
	return stances
}

// validatedLedger returns the most recent fully-validated ledger, or nil
// when no ledger service is wired or no ledger has been validated yet.
func (a *Adaptor) validatedLedger() *ledger.Ledger {
	if a.ledgerService == nil {
		return nil
	}
	return a.ledgerService.GetValidatedLedger()
}

// validatedRules returns the amendment Rules of the currently-validated
// ledger, or nil when no ledger service is wired or no ledger has been
// validated yet.
func (a *Adaptor) validatedRules() *amendment.Rules {
	if l := a.validatedLedger(); l != nil {
		return l.Rules()
	}
	return nil
}

// featureEnabled reports whether the named amendment is enabled in rules.
// unknownDefault is returned when rules is nil or the feature name is not
// recognised — lax (true) for the validation-broadcast path, strict
// (false) for engine-level gates.
func featureEnabled(rules *amendment.Rules, name string, unknownDefault bool) bool {
	if rules == nil {
		return unknownDefault
	}
	f := amendment.FeatureByName(name)
	if f == nil {
		return unknownDefault
	}
	return rules.Enabled(f.ID)
}

// GetAmendmentVote returns the supported amendment IDs this validator votes FOR
// on the next flag ledger, filtered against already-enabled amendments and
// canonically sorted (so equal stances yield byte-identical validations). nil
// when there's nothing to vote for.
func (a *Adaptor) GetAmendmentVote() [][32]byte {
	stances := a.currentAmendmentStances()
	if len(stances) == 0 {
		return nil
	}

	// Filter out amendments already enabled on the validated ledger. No
	// ledger/rules → nothing filtered (an un-synced node isn't validating).
	rules := a.validatedRules()

	out := make([][32]byte, 0, len(stances))
	for id, stance := range stances {
		if stance != amendmentvote.VoteUp {
			continue
		}
		feature := amendment.FeatureByID(id)
		if feature == nil || feature.Supported != amendment.SupportedYes || feature.Vote == amendment.VoteObsolete || feature.Retired {
			continue
		}
		if rules != nil && rules.Enabled(id) {
			continue
		}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}

	// Canonical sort for byte-identical validations across validators.
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i][:], out[j][:]) < 0
	})
	return out
}

// IsFeatureEnabled reports whether the named amendment is enabled on the
// validated ledger's rules, gating optional STValidation fields (e.g.
// sfValidatedHash under featureHardenedValidations). Returns true on "unknown"
// (no service, pre-sync, or unrecognised name) as the safe mainnet default.
func (a *Adaptor) IsFeatureEnabled(name string) bool {
	return featureEnabled(a.validatedRules(), name, true)
}

// IsFeatureEnabledOnLedger reports whether the named amendment is enabled in
// the supplied ledger's own rules — a strict gate: any miss (nil ledger,
// unrecognised type, nil rules, unknown name) is "not enabled".
func (a *Adaptor) IsFeatureEnabledOnLedger(l consensus.Ledger, name string) bool {
	if l == nil {
		return false
	}
	w, ok := l.(*LedgerWrapper)
	if !ok {
		return false
	}
	return featureEnabled(w.Unwrap().Rules(), name, false)
}

// IsStandalone reports whether the node is configured for standalone
// (single-node) operation. Used by the engine to bypass the
// proposing-mode gate on flag-ledger pseudo-tx injection.
func (a *Adaptor) IsStandalone() bool {
	if a.ledgerService == nil {
		return false
	}
	return a.ledgerService.IsStandalone()
}

// IsUNLBlocked reports the UNL lock-down: an expired publisher list, or no
// listed validator left to trust.
func (a *Adaptor) IsUNLBlocked() bool {
	return a.unlRevoked.Load() || (a.unlBlocked != nil && a.unlBlocked())
}

// RefreshUNLState synchronously refreshes publisher expiry/rotation state and
// removes manifest-revoked validators from the effective trust view. This is
// the round-start safety boundary: callers may immediately read trust, quorum,
// and UNL deltas after it returns. Publisher cache writes and list broadcasts
// remain on the periodic publisher tick, outside this state-only path.
func (a *Adaptor) RefreshUNLState() {
	if a.refreshUNL != nil {
		a.refreshUNL()
	}
	a.dropRevokedValidators()
}

// IsAmendmentBlocked reports whether an unsupported amendment has activated.
func (a *Adaptor) IsAmendmentBlocked() bool {
	if a.ledgerService == nil {
		return false
	}
	return a.ledgerService.IsAmendmentBlocked()
}
