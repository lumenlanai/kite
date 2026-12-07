package daemon

func testDSHHistory(s *acpSession) []dshHistoryFact {
	_, facts, _, _ := s.rec.replayHistory()
	return facts
}
