package tx

import (
	"bytes"
	"fmt"
)

func verifyMetadataParity(meta *Metadata, direct []byte, directErr error) {
	viaMap, mapErr := serializeMetadataViaMap(meta)
	if (directErr == nil) != (mapErr == nil) || !bytes.Equal(direct, viaMap) {
		panic(fmt.Sprintf("metadata: direct writer diverges from map encoder:\n direct %X (err %v)\n map    %X (err %v)",
			direct, directErr, viaMap, mapErr))
	}
}
