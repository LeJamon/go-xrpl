package vault

import "github.com/LeJamon/go-xrpl/internal/ledger/state"

func serializeVault(v *vaultData) ([]byte, error) {
	return serializeVaultForRules(v, nil)
}

func vaultNumber(s string) (state.XRPLNumber, error) {
	return vaultNumberScaled(s, state.MantissaScaleSmall)
}
