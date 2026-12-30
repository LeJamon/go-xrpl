package config

import (
	"fmt"
	"strings"
)

// AmendmentsConfig represents the [amendments] section: the operator's
// amendment voting preferences. Entries are amendment names as defined in the
// amendment registry. Mirrors rippled's [amendments] (upvote) and
// [veto_amendments] (veto) stanzas.
type AmendmentsConfig struct {
	// Upvote lists amendments this node actively votes FOR, beyond the registry
	// defaults. Equivalent to rippled's [amendments] stanza.
	Upvote []string `toml:"upvote" mapstructure:"upvote"`

	// Veto lists amendments this node refuses to vote for. Equivalent to
	// rippled's [veto_amendments] stanza.
	Veto []string `toml:"veto" mapstructure:"veto"`
}

// Validate checks the names before the vote store determines which lists apply.
func (a *AmendmentsConfig) Validate() error {
	for _, names := range [][]string{a.Upvote, a.Veto} {
		for _, name := range names {
			if name == "" || strings.ContainsAny(name, " \t\r\n\v\f") {
				return fmt.Errorf("invalid amendment name %q", name)
			}
		}
	}
	return nil
}

// IsEmpty returns true when no operator amendment preferences are configured.
func (a *AmendmentsConfig) IsEmpty() bool {
	return len(a.Upvote) == 0 && len(a.Veto) == 0
}
