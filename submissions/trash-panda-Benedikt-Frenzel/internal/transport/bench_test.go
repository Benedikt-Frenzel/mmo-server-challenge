package transport

import (
	"math"
	"testing"
	"time"

	"trash-panda/internal/protocol"
)

// newBenchCore builds a core with one connected session and a discard sink.
func newBenchCore() (*core, uint32, Addr) {
	addr := addrA
	c := newCore(1, MaxPorts, time.Now, func(int, Addr, []byte) {}, func(int, int, Addr, []byte) {})
	cookie := c.cookie(addr, 7, c.epoch())
	c.onDatagram(0, addr, protocol.AppendConnect(nil, 7, cookie))
	sh := &c.shards[0]
	sh.mu.RLock()
	sid := sh.peers[addr]
	sh.mu.RUnlock()
	c.DrainInbound(make([]InboundEvent, 0, 8))
	return c, sid, addr
}

func BenchmarkInboundSteady(b *testing.B) {
	c, sid, addr := newBenchCore()
	move := protocol.AppendMove(nil, 1, 0.5, -0.5)
	d := make([]byte, 0, protocol.DGramMax)
	dst := make([]InboundEvent, 0, 8)
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%128 == 0 {
			c.tick(now)
		}
		d = d[:0]
		var at int
		d, at = protocol.AppendDataHeader(d, sid, 1, 0, uint32(i+2), 0, 1)
		d = protocol.AppendRel(d, uint32(i+1), move)
		protocol.SetNRel(d, at, 1)
		c.onDatagram(0, addr, d)
		dst = c.DrainInbound(dst)
	}
	if n := c.sessionCount(); n != 1 {
		b.Fatalf("session count = %d, want 1", n)
	}
	_ = dst
}

func BenchmarkSendTickBatchSteady(b *testing.B) {
	c, sid, addr := newBenchCore()
	rel := [][]byte{protocol.AppendMove(nil, 1, 0.5, -0.5)}
	unrel := protocol.AppendState(nil, 1, make([]byte, 48*protocol.StateRecordSize))
	ack, _ := protocol.AppendDataHeader(nil, sid, math.MaxUint32, 0, 1, 0, 1)
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%128 == 0 {
			c.tick(now)
		}
		c.SendTickBatch(0, sid, uint32(i+1), rel, unrel)
		c.onDatagram(0, addr, ack)
	}
	if n := c.sessionCount(); n != 1 {
		b.Fatalf("session count = %d, want 1", n)
	}
}

// TestHotPathZeroAlloc asserts what the benchmarks report: steady-state
// inbound decoding and outbound packing do not touch the heap.
func TestHotPathZeroAlloc(t *testing.T) {
	c, sid, addr := newBenchCore()
	move := protocol.AppendMove(nil, 1, 0.5, -0.5)
	d := make([]byte, 0, protocol.DGramMax)
	dst := make([]InboundEvent, 0, 8)
	seq := uint32(1)
	if got := testing.AllocsPerRun(100, func() {
		d = d[:0]
		var at int
		d, at = protocol.AppendDataHeader(d, sid, 1, 0, seq+1, 0, 1)
		d = protocol.AppendRel(d, seq, move)
		protocol.SetNRel(d, at, 1)
		seq++
		c.onDatagram(0, addr, d)
		dst = c.DrainInbound(dst)
	}); got != 0 {
		t.Fatalf("inbound: %v allocs/op", got)
	}

	rel := [][]byte{move}
	unrel := protocol.AppendState(nil, 1, make([]byte, 48*protocol.StateRecordSize))
	ack, _ := protocol.AppendDataHeader(nil, sid, math.MaxUint32, 0, 1, 0, 1)
	if got := testing.AllocsPerRun(100, func() {
		c.SendTickBatch(0, sid, 1, rel, unrel)
		c.onDatagram(0, addr, ack)
	}); got != 0 {
		t.Fatalf("outbound: %v allocs/op", got)
	}
	_ = dst
}
