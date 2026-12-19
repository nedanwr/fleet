package plane

import (
	"testing"
	"time"
)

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

// DropFeatures makes nodeID's session look like one from a node before
// v0.1.0-beta.2, which sent no features in its hello, until restore is called.
func (p *Plane) DropFeatures(nodeID string) (restore func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	h := &p.sessions[nodeID].hello
	old := h.Features
	h.Features = nil
	return func() { h.Features = old }
}

// SetMCPBridgeWait sets how long MCPBridge waits for a plane to start, until
// the test ends.
func SetMCPBridgeWait(t testing.TB, d time.Duration) {
	old := mcpBridgeWait
	mcpBridgeWait = d
	t.Cleanup(func() { mcpBridgeWait = old })
}
