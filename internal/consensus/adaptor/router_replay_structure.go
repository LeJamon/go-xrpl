package adaptor

// Includes map capacity at the prepared limit and transient growth overlap.
const standardReplayMapMemoryBytes = standardReplayPreparedLimit * 128

func (p *replayPipeline) prepareEntriesLocked() bool {
	if p.entries != nil {
		return true
	}
	account := p.admission.budget
	if account != nil && !account.TryReserveReplayHead(standardReplayMapMemoryBytes) {
		return false
	}
	p.entriesMemory = account
	p.entries = make(map[uint32]*standardReplayEntry, standardReplayPreparedLimit)
	return true
}

func (p *replayPipeline) dropEntriesLocked() {
	p.entries = nil
	if account := p.entriesMemory; account != nil {
		p.entriesMemory = nil
		account.ReleaseReplayHead(standardReplayMapMemoryBytes)
	}
}
