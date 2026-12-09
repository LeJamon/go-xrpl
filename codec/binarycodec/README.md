# Binary Codec

This package contains functions to encode/decode to/from the [ripple binary serialization format](https://xrpl.org/serialization.html).

## API

### Encode

```go
encoded, err := binarycodec.Encode(jsonObject)
```

### Decode

```go
json, err := binarycodec.Decode(hexEncodedString)
```
### EncodeForMultisigningRole

```go
encoded, err := binarycodec.EncodeForMultisigningRole(jsonObject, xrpAccountID, binarycodec.TransactionRole, false)
```

### EncodeForSigning

```go
encoded, err := binarycodec.EncodeForSigning(jsonObject)
```

### EncodeForSigningClaim

```go
encoded, err := binarycodec.EncodeForSigningClaim(jsonObject)
```
