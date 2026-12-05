package core

import (
	"encoding/binary"
	"testing"
)

func TestParseSRVPortFromMDNS(t *testing.T) {
	// Build a minimal synthetic mDNS response with 1 PTR answer and 1 SRV additional record (port 41235).
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[6:8], 1)   // ANCOUNT = 1
	binary.BigEndian.PutUint16(pkt[10:12], 1) // ARCOUNT = 1

	// Answer RR: name=0x00 (root), TYPE=PTR(12), CLASS=IN(1), TTL=120, RDLENGTH=1, RDATA=0x00
	pkt = append(pkt, 0x00, 0x00, 0x0c, 0x00, 0x01, 0x00, 0x00, 0x00, 0x78, 0x00, 0x01, 0x00)

	// Additional RR: name=0x00, TYPE=SRV(33), CLASS=IN(1), TTL=120, RDLENGTH=7,
	// RDATA = priority(0) weight(0) port(41235 = 0xA113) target(0x00)
	pkt = append(pkt, 0x00, 0x00, 0x21, 0x00, 0x01, 0x00, 0x00, 0x00, 0x78, 0x00, 0x07)
	pkt = append(pkt, 0x00, 0x00, 0x00, 0x00, 0xA1, 0x13, 0x00)

	port, ok := parseSRVPortFromMDNS(pkt)
	if !ok {
		t.Fatalf("expected SRV port to be parsed")
	}
	if port != 41235 {
		t.Fatalf("expected port 41235, got %d", port)
	}
}
