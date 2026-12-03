package service

import (
	"context"
	"slices"
	"strconv"

	addresscodec "github.com/LeJamon/go-xrpl/codec/addresscodec"
	"github.com/LeJamon/go-xrpl/internal/ledger/service/svcerr"
	"github.com/LeJamon/go-xrpl/internal/ledger/state"
	"github.com/LeJamon/go-xrpl/keylet"
	ledgerentry "github.com/LeJamon/go-xrpl/ledger/entry"
	"github.com/LeJamon/go-xrpl/protocol"
)

// NFTOfferInfo represents an individual NFToken offer for nft_buy_offers/nft_sell_offers RPC
type NFTOfferInfo struct {
	NFTOfferIndex string // Hex string of offer key
	Flags         uint32 // Offer flags
	Owner         string // Owner address (base58)
	Amount        any    // XRP drops (string) or IOU amount (map)
	Destination   string // Optional destination address
	Expiration    uint32 // Optional expiration timestamp
}

// NFTOffersResult contains the result of nft_buy_offers/nft_sell_offers RPC
type NFTOffersResult struct {
	NFTID       string         // NFToken ID (hex)
	Offers      []NFTOfferInfo // Array of offers
	LedgerIndex uint32         // Ledger sequence
	LedgerHash  [32]byte       // Ledger hash
	Validated   bool           // Whether ledger is validated
	Limit       uint32         // Limit used (only when paginating)
	Marker      string         // Next page marker (only when more results)
}

// GetNFTBuyOffers retrieves buy offers for an NFToken
// Reference: rippled NFTOffers.cpp enumerateNFTOffers with nft_buys keylet
func (s *Service) GetNFTBuyOffers(ctx context.Context, nftID [32]byte, ledgerIndex string, limit uint32, marker string) (*NFTOffersResult, error) {
	return s.getNFTOffers(ctx, nftID, ledgerIndex, limit, marker, false)
}

// GetNFTSellOffers retrieves sell offers for an NFToken
// Reference: rippled NFTOffers.cpp enumerateNFTOffers with nft_sells keylet
func (s *Service) GetNFTSellOffers(ctx context.Context, nftID [32]byte, ledgerIndex string, limit uint32, marker string) (*NFTOffersResult, error) {
	return s.getNFTOffers(ctx, nftID, ledgerIndex, limit, marker, true)
}

// getNFTOffers is the common implementation for both buy and sell offers
// Reference: rippled NFTOffers.cpp enumerateNFTOffers
func (s *Service) getNFTOffers(ctx context.Context, nftID [32]byte, ledgerIndex string, limit uint32, marker string, isSellOffers bool) (*NFTOffersResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetLedger, validated, err := s.resolveLedgerForQuery(ctx, ledgerIndex)
	if err != nil {
		if err == svcerr.ErrLedgerNotFound {
			return nil, svcerr.ErrLedgerNotFound
		}
		return nil, err
	}

	// Get the directory keylet for buy or sell offers
	var dirKey keylet.Keylet
	if isSellOffers {
		dirKey = keylet.NFTSells(nftID)
	} else {
		dirKey = keylet.NFTBuys(nftID)
	}

	// Check if the directory exists
	exists, err := targetLedger.ExistsContext(ctx, dirKey)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, svcerr.ErrObjectNotFound
	}

	result := &NFTOffersResult{
		NFTID:       protocol.Hash256Hex(nftID),
		Offers:      make([]NFTOfferInfo, 0),
		LedgerIndex: targetLedger.Sequence(),
		LedgerHash:  targetLedger.Hash(),
		Validated:   validated,
	}

	readPage := func(pageNumber uint64) (*state.DirectoryNode, error) {
		pageKeylet := keylet.DirPage(dirKey.Key, pageNumber)
		pageData, err := targetLedger.ReadContext(ctx, pageKeylet)
		if err != nil {
			return nil, err
		}
		if pageData == nil {
			return nil, nil
		}
		return state.ParseDirectoryNode(pageData)
	}

	var markerKey [32]byte
	var page uint64
	reserve := limit
	markerFound := marker == ""
	if markerFound {
		reserve++
	} else {
		if marker != "0" {
			markerKey, err = protocol.Hash256FromHex(marker)
			if err != nil {
				return nil, svcerr.ErrInvalidMarker
			}
		}

		// Verify the marker offer exists and belongs to this NFT
		markerKeylet := keylet.Keylet{Type: ledgerentry.TypeNFTokenOffer, Key: markerKey}
		offerData, err := targetLedger.ReadContext(ctx, markerKeylet)
		if err != nil {
			return nil, err
		}

		// Parse the offer to verify NFTokenID matches
		markerOffer, err := state.ParseNFTokenOfferLegacy(offerData)
		if err != nil || markerOffer.NFTokenID != nftID || (markerOffer.Flags&ledgerentry.LsfSellNFToken != 0) != isSellOffers {
			return nil, svcerr.ErrInvalidMarker
		}
		offerInfo, err := s.buildNFTOfferInfo(markerKey, markerOffer)
		if err != nil {
			return nil, err
		}
		result.Offers = append(result.Offers, offerInfo)
		if hint := markerOffer.NFTokenOfferNode; hint != 0 {
			hinted, err := readPage(hint)
			if err != nil {
				return nil, err
			}
			if hinted != nil && slices.Contains(hinted.Indexes, markerKey) {
				page = hint
			}
		}
	}

	var collected uint32

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node, err := readPage(page)
		if err != nil {
			return nil, err
		}
		if node == nil {
			break
		}

		for _, offerKey := range node.Indexes {
			if !markerFound {
				if offerKey == markerKey {
					markerFound = true
				}
				continue
			}

			if err := ctx.Err(); err != nil {
				return nil, err
			}
			offerData, err := targetLedger.ReadContext(ctx, keylet.Keylet{Type: ledgerentry.TypeNFTokenOffer, Key: offerKey})
			if err != nil {
				return nil, err
			}
			if offerData == nil {
				continue
			}

			offer, err := state.ParseNFTokenOfferLegacy(offerData)
			if err != nil {
				continue
			}

			collected++
			if collected == reserve {
				result.Limit = limit
				result.Marker = protocol.Hash256Hex(offerKey)
				return result, nil
			}
			offerInfo, err := s.buildNFTOfferInfo(offerKey, offer)
			if err != nil {
				return nil, err
			}
			result.Offers = append(result.Offers, offerInfo)
			// With no marker, the maximum admin limit wraps reserve to zero.
			if reserve == 0 {
				return result, nil
			}
		}

		if node.IndexNext == 0 {
			break
		}
		page = node.IndexNext
	}

	if !markerFound {
		return nil, svcerr.ErrInvalidMarker
	}

	return result, nil
}

// buildNFTOfferInfo converts a parsed offer to the RPC response format
func (s *Service) buildNFTOfferInfo(offerKey [32]byte, offer *state.NFTokenOfferData) (NFTOfferInfo, error) {
	info := NFTOfferInfo{
		NFTOfferIndex: protocol.Hash256Hex(offerKey),
		Flags:         offer.Flags,
	}

	// Convert owner to base58 address
	ownerAddr, err := addresscodec.EncodeAccountIDToClassicAddress(offer.Owner[:])
	if err != nil {
		return info, err
	}
	info.Owner = ownerAddr

	// Format amount - either XRP drops or IOU
	if offer.AmountIOU != nil {
		// IOU amount
		issuerAddr, err := addresscodec.EncodeAccountIDToClassicAddress(offer.AmountIOU.Issuer[:])
		if err != nil {
			return info, err
		}
		info.Amount = map[string]string{
			"currency": offer.AmountIOU.Currency,
			"issuer":   issuerAddr,
			"value":    offer.AmountIOU.Value,
		}
	} else {
		// XRP amount as string (drops)
		amount := strconv.FormatUint(offer.Amount, 10)
		if offer.Negative {
			amount = "-" + amount
		}
		info.Amount = amount
	}

	// Add optional destination
	if offer.HasDestination {
		destAddr, err := addresscodec.EncodeAccountIDToClassicAddress(offer.Destination[:])
		if err == nil {
			info.Destination = destAddr
		}
	}

	// Add optional expiration
	if offer.Expiration > 0 {
		info.Expiration = offer.Expiration
	}

	return info, nil
}
