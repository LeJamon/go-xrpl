package node

import (
	"github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/internal/manifest"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
	validatorlist "github.com/LeJamon/go-xrpl/internal/validator/list"
)

type validatorStatus interface {
	GetTrustedMasterKeys() [][33]byte
	GetListedMasterKeys() [][33]byte
	IsUNLBlocked() bool
	GetNegativeUNLMasters() [][33]byte
	GetValidatorSigningKey() ([33]byte, error)
}

func bindValidatorStatus(dst *types.ServiceGraphBuilder, validators validatorStatus, staticKeys func() [][33]byte, manifests *manifest.Cache, list *validatorlist.Aggregator) {
	if manifests != nil {
		dst.Manifests = manifests
		dst.SigningKeysBase58 = func() map[string]string {
			keys := manifests.MasterToSigning()
			if len(keys) == 0 {
				return nil
			}
			return signingKeysBase58(keys, validators.GetTrustedMasterKeys(), list)
		}
	}
	dst.ValidatorList = &validatorListReader{
		agg:               list,
		trustedMasterKeys: validators.GetTrustedMasterKeys,
		listedMasterKeys:  validators.GetListedMasterKeys,
		unlBlocked:        validators.IsUNLBlocked,
	}
	dst.UNLBlocked = validators.IsUNLBlocked

	// Reload replaces the static keys and may change the merged trust set.
	dst.LocalStaticTrustedKeysBase58 = func() []string {
		return validatorKeysBase58(staticKeys())
	}
	dst.TrustedValidatorKeysBase58 = func() []string {
		return validatorKeysBase58(validators.GetTrustedMasterKeys())
	}
	dst.NegativeUNLBase58 = func() []string {
		masters := validators.GetNegativeUNLMasters()
		if len(masters) == 0 {
			return nil
		}
		return validatorKeysBase58(masters)
	}
	if pk, err := validators.GetValidatorSigningKey(); err == nil {
		dst.ValidatorPublicKey = pk[:]
	}
}

// A gossiped manifest can belong to a validator outside every configured list.
func signingKeysBase58(keys map[[33]byte][33]byte, trusted [][33]byte, list *validatorlist.Aggregator) map[string]string {
	listed := make(map[[33]byte]struct{}, len(trusted))
	for _, master := range trusted {
		listed[master] = struct{}{}
	}
	if list != nil {
		for master := range keys {
			if list.IsMasterListed(master) {
				listed[master] = struct{}{}
			}
		}
	}
	if len(listed) == 0 {
		return nil
	}
	out := make(map[string]string, len(listed))
	for master, signing := range keys {
		if _, ok := listed[master]; !ok {
			continue
		}
		m, masterOK := validatorKeyBase58(master)
		s, signingOK := validatorKeyBase58(signing)
		if masterOK && signingOK {
			out[m] = s
		}
	}
	return out
}

func validatorKeyBase58(key [33]byte) (string, bool) {
	encoded, err := addresscodec.EncodeNodePublicKey(key[:])
	return encoded, err == nil
}

func validatorKeysBase58(keys [][33]byte) []string {
	encoded := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, ok := validatorKeyBase58(key); ok {
			encoded = append(encoded, value)
		}
	}
	return encoded
}
