package query

// BookOffer represents an offer in an order book. The wire shape mirrors
// rippled's SLE-derived JSON (NetworkOPsImp::getBookPage uses
// sleOffer->getJson(JsonOptions::none)).
type BookOffer struct {
	Account           string           `json:"Account"`
	BookDirectory     string           `json:"BookDirectory"`
	BookNode          string           `json:"BookNode"`
	Expiration        uint32           `json:"Expiration,omitempty"`
	Flags             uint32           `json:"Flags"`
	LedgerEntryType   string           `json:"LedgerEntryType"`
	OwnerNode         string           `json:"OwnerNode"`
	PreviousTxnID     string           `json:"PreviousTxnID"`
	PreviousTxnLgrSeq uint32           `json:"PreviousTxnLgrSeq"`
	Sequence          uint32           `json:"Sequence"`
	TakerGets         any              `json:"TakerGets"`
	TakerPays         any              `json:"TakerPays"`
	DomainID          string           `json:"DomainID,omitempty"`
	AdditionalBooks   []map[string]any `json:"AdditionalBooks,omitempty"`
	Index             string           `json:"index"`
	Quality           string           `json:"quality"`
	OwnerFunds        string           `json:"owner_funds,omitempty"`
	TakerGetsFunded   any              `json:"taker_gets_funded,omitempty"`
	TakerPaysFunded   any              `json:"taker_pays_funded,omitempty"`
	// Proof carries the SHAMap state-tree proof (leaf-to-root, upper-case
	// hex) for this offer's key when GetBookOffers is called with
	// withProofs=true. See the GetBookOffers doc for the rippled divergence.
	Proof []string `json:"proof,omitempty"`
}

type BookOffersResult struct {
	LedgerIndex uint32      `json:"ledger_index"`
	LedgerHash  [32]byte    `json:"ledger_hash"`
	Offers      []BookOffer `json:"offers"`
	Validated   bool        `json:"validated"`
	// Marker is the resume token returned when the book has more offers than
	// the request's limit. It is the 64-char hex `index` of the last offer
	// emitted in this page; passing it back in a follow-up request continues
	// the walk after that offer. go-xrpl extension — rippled accepts a marker
	// parameter (BookOffers.cpp:201-214) but its NetworkOPsImp::getBookPage
	// implementation never reads or emits one (NetworkOPs.cpp:4627 comments
	// out the response field).
	//
	// Callers paginating across multiple pages should pin the ledger via
	// ledger_index or ledger_hash on every follow-up call. The default
	// "current" ledger advances between calls, so an offer indexed by the
	// marker can be consumed by a concurrent Payment/OfferCreate; the next
	// call then returns ErrStaleMarker. Pinning the ledger guarantees the
	// marker resolves for the duration of the walk.
	Marker string `json:"marker,omitempty"`
}
