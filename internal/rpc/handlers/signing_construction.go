package handlers

import (
	"bytes"
	"encoding/hex"
	"errors"

	"github.com/LeJamon/go-xrpl/amendment"
	binarytypes "github.com/LeJamon/go-xrpl/codec/binarycodec/types"
	"github.com/LeJamon/go-xrpl/internal/rpc/rpcerrors"
	"github.com/LeJamon/go-xrpl/internal/tx"
	"github.com/LeJamon/go-xrpl/internal/tx/sign"
)

func signingPayloadError(operation string, err error) *rpcerrors.RpcError {
	if errors.Is(err, binarytypes.ErrInvalidPathSet) {
		return rpcerrors.RpcErrorUnableToSterilize()
	}
	return rpcInternalError(operation, err)
}

func validateSigningConstruction(blob string, rules *amendment.Rules) *rpcerrors.RpcError {
	raw, err := hex.DecodeString(blob)
	if err != nil {
		return rpcInternalError("signing: transaction decoding failed", err)
	}
	transaction, err := tx.ParseFromBinary(raw)
	if err != nil {
		return rpcerrors.RpcErrorUnableToSterilize()
	}
	if sign.CheckSTTxSignature(transaction, rules, true) != "" ||
		tx.TransactionLocalChecksFailureReason(transaction) != "" {
		return rpcerrors.RpcErrorSigningInvalidSignature()
	}
	if !bytes.Equal(transaction.GetRawBytes(), raw) {
		return rpcerrors.RpcErrorUnableToSterilize()
	}
	return nil
}
