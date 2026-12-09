package lending

func serializeLoanBroker(b *loanBrokerData) ([]byte, error) {
	return serializeLoanBrokerForRules(b, nil)
}

func serializeLoan(l *loanData) ([]byte, error) {
	return serializeLoanForRules(l, nil)
}
