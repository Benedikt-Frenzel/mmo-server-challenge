package transport

import (
	"bytes"
	"testing"
	"time"

	"trash-panda/internal/protocol"
)

// TestSendTickBatchScratchOverflow forces the per-tick scratch to overflow
// between two sessions: the worker must flush what it already packed, reset
// the scratch and keep going without losing either session's datagrams.
func TestSendTickBatchScratchOverflow(t *testing.T) {
	var sent [][]byte
	c := newCore(1, MaxPorts, time.Now,
		func(int, Addr, []byte) {},
		func(_ int, _ int, _ Addr, d []byte) { sent = append(sent, append([]byte(nil), d...)) })
	flushes := 0
	c.flush = func(w int) {
		flushes++
		c.resetScratch(w)
	}
	// One session's worth of room: the second SendTickBatch cannot fit.
	c.scratch[0] = make([]byte, 0, maxPackBytes)

	connect := func(addr Addr, nonce uint64) uint32 {
		sh := &c.shards[0]
		c.onDatagram(0, addr, protocol.AppendConnect(nil, nonce, c.cookie(addr, nonce, c.epoch())))
		sh.mu.RLock()
		id := sh.peers[addr]
		sh.mu.RUnlock()
		return id
	}
	idA := connect(addrA, 1)
	idB := connect(addrB, 2)
	c.DrainInbound(nil)

	snapshot := func(tick uint32) []byte {
		recs := make([]byte, 48*protocol.StateRecordSize)
		for i := range recs {
			recs[i] = byte(tick)
		}
		d := protocol.AppendState(nil, uint32(len(recs)/protocol.StateRecordSize), recs)
		return protocol.AppendTickEnd(d, tick, 1, 0, 0, 0, 0)
	}
	wantA, wantB := snapshot(1), snapshot(2)
	c.SendTickBatch(0, idA, 1, nil, wantA)
	c.SendTickBatch(0, idB, 2, nil, wantB)

	if flushes != 1 {
		t.Fatalf("flushed %d times, want 1", flushes)
	}
	if len(sent) == 0 {
		t.Fatal("no datagrams emitted")
	}
	var gotA, gotB []byte
	for _, d := range sent {
		data := decodeData(t, d)
		switch data.Session {
		case idA:
			gotA = append(gotA, data.Unrel...)
		case idB:
			gotB = append(gotB, data.Unrel...)
		default:
			t.Fatalf("datagram for unknown session %d", data.Session)
		}
	}
	if !bytes.Equal(gotA, wantA) || !bytes.Equal(gotB, wantB) {
		t.Fatalf("reassembled snapshots differ from the packed ones (A %d/%d, B %d/%d bytes)",
			len(gotA), len(wantA), len(gotB), len(wantB))
	}
}
