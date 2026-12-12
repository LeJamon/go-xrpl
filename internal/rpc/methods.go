package rpc

import (
	"fmt"
	"slices"

	"github.com/LeJamon/go-xrpl/internal/rpc/handlers"
	"github.com/LeJamon/go-xrpl/internal/rpc/types"
)

func defaultMethodRegistry() *types.MethodRegistry {
	registry, err := handlers.BuildRegistry()
	if err != nil {
		panic(err)
	}
	return registry
}

// ValidateDisabledPublicRPCs checks the startup method list against the
// published RPC catalogue. Unknown names are configuration errors rather than
// silently ignored typos.
func ValidateDisabledPublicRPCs(names []string) error {
	if len(names) == 0 {
		return nil
	}
	known := defaultMethodRegistry()
	unknown := make([]string, 0)
	for _, name := range names {
		if _, ok := known.Get(name); !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	return fmt.Errorf("unknown RPC methods in disabled_public_rpcs: %v", unknown)
}
