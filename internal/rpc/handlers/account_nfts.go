package handlers

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"

	ledgerselector "github.com/LeJamon/go-xrpl/internal/ledger/selector"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

// AccountNftsMethod handles account_nfts: it enumerates the NFTs the account
// owns, read from its NFTokenPage entries.
type AccountNftsMethod struct{ baseHandler }

func (m *AccountNftsMethod) Handle(ctx *types.RpcContext, params json.RawMessage) (any, *rpcerrors.RpcError) {
	selection, selErr := parseLedgerSelectorParams(params, ledgerselector.Current())
	if selErr != nil {
		return nil, selErr
	}
	fields, account, parseErr := accountPageParams(params)
	if parseErr != nil {
		return nil, parseErr
	}
	if !types.IsValidClassicAddress(account) {
		return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
	}
	limit, limitErr := readLimitField(params, limitAccountNFTokens, ctx.Role.IsUnlimited())
	if limitErr != nil {
		return nil, limitErr
	}
	marker, markerErr := markerString(fields["marker"])
	if markerErr != nil {
		return nil, markerErr
	}
	if _, present := fields["marker"]; present {
		if _, ok := parseUint256Hex(marker); !ok {
			return nil, rpcerrors.RpcErrorInvalidField("marker")
		}
	}
	if err := requireLedgerService(ctx.Services); err != nil {
		return nil, err
	}
	ledgerIndex, ledgerFields, queryCtx, selErr := resolveAccountPage(ctx, selection, account, "Failed to get account information", false)
	if selErr != nil {
		return nil, selErr
	}
	result, err := ctx.Services.Ledger().GetAccountNFTs(
		queryCtx,
		account,
		ledgerIndex,
		limit,
		marker,
	)
	if err != nil {
		if rerr := mapLedgerLookupErr(err); rerr != nil {
			return nil, rerr
		}
		if errors.Is(err, svcerr.ErrAccountNotFound) {
			return nil, rpcerrors.RpcErrorActNotFound("Account not found.")
		}
		if errors.Is(err, svcerr.ErrAccountMalformed) {
			return nil, rpcerrors.RpcErrorActMalformed("Account malformed.")
		}
		if errors.Is(err, svcerr.ErrInvalidMarker) || errors.Is(err, svcerr.ErrStaleMarker) {
			return nil, rpcerrors.RpcErrorInvalidField("marker")
		}
		return nil, rpcInternalError("account_nfts: ledger query failed", err)
	}

	// Build NFTs array with proper field handling
	nfts := make([]map[string]any, len(result.AccountNFTs))
	for i, nft := range result.AccountNFTs {
		nftObj := map[string]any{
			"Flags":        nft.Flags,
			"Issuer":       nft.Issuer,
			"NFTokenID":    nft.NFTokenID,
			"NFTokenTaxon": nft.NFTokenTaxon,
			"nft_serial":   nft.NFTSerial,
		}

		// Add optional fields only if they have values
		if nft.URI != "" {
			nftObj["URI"] = strings.ToUpper(nft.URI)
		}
		if nft.TransferFee > 0 {
			nftObj["TransferFee"] = nft.TransferFee
		}

		nfts[i] = nftObj
	}

	response := map[string]any{
		"account_nfts": nfts,
	}
	mergeLedgerFields(response, ledgerFields)

	if result.Marker != "" {
		response["marker"] = result.Marker
		response["limit"] = limit
	} else {
		response["account"] = result.Account
		setLoadMedium(ctx)
	}

	return response, nil
}
