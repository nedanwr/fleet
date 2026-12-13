package plane

// PendingCalls returns a probe counting the calls the plane has open on
// nodeID's current session, which it keeps watching after the session ends.
func (p *Plane) PendingCalls(nodeID string) func() int {
	p.mu.Lock()
	s := p.sessions[nodeID]
	p.mu.Unlock()
	return s.pending.Len
}

// MarkClosing marks nodeID's session closed without closing its connection,
// as session.close does before its asynchronous close runs.
func (p *Plane) MarkClosing(nodeID string) {
	p.mu.Lock()
	s := p.sessions[nodeID]
	p.mu.Unlock()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// HoldRevoke starts a revocation of nodeID, without deleting it, until the
// returned func is called.
func (p *Plane) HoldRevoke(nodeID string) func() {
	_, done := p.beginRevoke(nodeID)
	return done
}
