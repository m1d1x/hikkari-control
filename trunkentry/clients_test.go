package main

import "testing"

// A client's socket past its own FIN resends only that FIN, to a client that
// may be gone (3.12: 355 such on aezamsk1 beside 16 live made the leg read
// 92% lost). The leg counts the sockets that still carry data, and those only.
func TestTheClientsLegLeavesOutASocketPastItsFin(t *testing.T) {
	legs := newClientLegs()
	live := tcpSample{State: tcpEstablished, SegsOut: 100, Retrans: 1, RTT: 3e6}
	closing := tcpSample{State: 4 /* FIN_WAIT1 */, SegsOut: 40, Retrans: 37, RTT: 3e6}
	legs.addLocked(tcpSample{}, live)
	legs.addLocked(tcpSample{}, closing)
	if legs.segs != 100 || legs.retrans != 1 || len(legs.rtts) != 1 {
		t.Fatalf("segs %d retrans %d rtts %d: want the live socket's alone", legs.segs, legs.retrans, len(legs.rtts))
	}
	peerClosed := tcpSample{State: tcpCloseWait, SegsOut: 10, Retrans: 0, RTT: 3e6}
	legs.addLocked(tcpSample{}, peerClosed)
	if legs.segs != 110 {
		t.Fatalf("segs %d: a socket whose peer closed still sends data and counts", legs.segs)
	}
}
