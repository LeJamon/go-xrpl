# 0010 — Portable codecs and native seed decoding

## Status

Accepted. Updates the list of portable packages in
[ADR 0007](0007-native-secp256k1.md). The native secp256k1 decision still applies.

## Context

Address parsing and key derivation for ledger entries use encodings and
hashes. These operations previously pulled in a native signing dependency
because `addresscodec.DecodeSeed` returns a concrete signing algorithm
along with the decoded seed. Moving address operations into a second public
package would also make it easier for callers to encounter different named
error types for the same operation.

## Decision

Keep the address API and its error types in `codec/addresscodec`. Build
`DecodeSeed` only with CGO so it can return the existing Ed25519 or
secp256k1 implementation. All other address operations, including
`EncodeSeed`, are available with CGO disabled.

## Consequences

The binary codec, `keylet`, `ledger/entry` and relational storage can be used
without native signing dependencies. CI checks the portable builds and runs
tests on 32-bit Linux. Consumers that call `DecodeSeed` need CGO, even for
an Ed25519 seed. The [daemon build](0006-cgo-required-for-daemon.md)
continues to require native cryptography and peer TLS.
