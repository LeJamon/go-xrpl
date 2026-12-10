package nftoken

import (
	"encoding/hex"

	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/ter"
)

func resolveTokenAndOwner(
	base *tx.BaseTx,
	tokenValue, ownerValue string,
	accountID [20]byte,
) ([32]byte, [20]byte, error) {
	tokenBytes, err := hex.DecodeString(tokenValue)
	if err != nil || len(tokenBytes) != 32 {
		return [32]byte{}, [20]byte{}, ter.Errorf(ter.TemINVALID, "invalid NFTokenID")
	}
	var tokenID [32]byte
	copy(tokenID[:], tokenBytes)

	ownerID := accountID
	if base.FieldPresent("Owner", ownerValue != "") {
		ownerID, err = tx.DecodeAccountIDField(ownerValue, true)
		if err != nil {
			return [32]byte{}, [20]byte{}, err
		}
	}
	return tokenID, ownerID, nil
}
