package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

// ---------------------------------------------------------------- helpers

// testClient drives the client half of the UDP protocol against an
// InMemoryAdapter, exactly like tide-bot's ClientConn does.
type testClient struct {
	tb       testing.TB
	a        *transport.InMemoryAdapter
	sock     int
	addr     transport.Addr
	nonce    uint64
	cookie   uint64
	session  uint32
	nextSeq  uint32
	recvNext uint32
	ack      []byte
}

func newTestClient(tb testing.TB, a *transport.InMemoryAdapter, sock int, port uint16, nonce uint64) *testClient {
	return &testClient{
		tb:       tb,
		a:        a,
		sock:     sock,
		addr:     transport.Addr{IP: [4]byte{127, 0, 0, 1}, Port: port},
		nonce:    nonce,
		nextSeq:  1,
		recvNext: 1,
	}
}

func (c *testClient) inject(d []byte) { c.a.Inject(c.sock, c.addr, d) }

func (c *testClient) hello() {
	c.inject(protocol.AppendHello(nil, c.nonce))
	sent := c.a.TakeSent(nil)
	if len(sent) != 1 {
		c.tb.Fatalf("HELLO got %d replies, want 1", len(sent))
	}
	n, cookie, err := protocol.DecodeChallenge(sent[0].Data)
	if err != nil || n != c.nonce {
		c.tb.Fatalf("CHALLENGE nonce %#x, %v; want %#x", n, err, c.nonce)
	}
	c.cookie = cookie
}

func (c *testClient) connect() {
	c.inject(protocol.AppendConnect(nil, c.nonce, c.cookie))
	sent := c.a.TakeSent(nil)
	if len(sent) != 1 {
		c.tb.Fatalf("CONNECT got %d replies, want 1", len(sent))
	}
	n, sid, err := protocol.DecodeAccept(sent[0].Data)
	if err != nil || n != c.nonce || sid == 0 {
		c.tb.Fatalf("ACCEPT nonce %#x session %d, %v", n, sid, err)
	}
	c.session = sid
}

// send queues whole frames as one reliable message.
func (c *testClient) send(frames ...[]byte) {
	var body []byte
	for _, f := range frames {
		body = append(body, f...)
	}
	d, at := protocol.AppendDataHeader(nil, c.session, c.recvNext, 0, c.nextSeq, 0, 1)
	d = protocol.AppendRel(d, c.nextSeq, body)
	protocol.SetNRel(d, at, 1)
	c.nextSeq++
	c.inject(d)
}

// keepalive acks everything the server sent this tick and sends an empty DATA
// so the session never idles out.
func (c *testClient) keepalive(sent [][]byte) {
	next := c.recvNext
	for _, dg := range sent {
		if len(dg) < protocol.DataHdr || dg[0] != protocol.KindData {
			continue
		}
		data, err := protocol.DecodeData(dg, nil)
		if err != nil || data.Session != c.session {
			continue
		}
		if data.RelNext > next {
			next = data.RelNext
		}
	}
	c.recvNext = next
	d, at := protocol.AppendDataHeader(nil, c.session, c.recvNext, 0, c.nextSeq, 0, 1)
	protocol.SetNRel(d, at, 0)
	c.inject(d)
}

type gotFrame struct {
	session uint32
	op      uint8
	payload []byte
}

func takeOwned(a *transport.InMemoryAdapter) [][]byte {
	sent := a.TakeSent(nil)
	out := make([][]byte, len(sent))
	for i := range sent {
		out[i] = append([]byte(nil), sent[i].Data...)
	}
	return out
}

func decodeSent(tb testing.TB, sent [][]byte) []gotFrame {
	var out []gotFrame
	for _, dg := range sent {
		if len(dg) < protocol.DataHdr || dg[0] != protocol.KindData {
			continue
		}
		data, err := protocol.DecodeData(dg, nil)
		if err != nil {
			tb.Fatalf("DecodeData: %v", err)
		}
		add := func(buf []byte) {
			for p := 0; p < len(buf); {
				f, n, err := protocol.DecodeFrame(buf[p:])
				if err != nil {
					tb.Fatalf("DecodeFrame: %v", err)
				}
				out = append(out, gotFrame{session: data.Session, op: f.Opcode, payload: append([]byte(nil), f.Payload...)})
				p += n
			}
		}
		for _, r := range data.Rel {
			add(r.Body)
		}
		add(data.Unrel)
	}
	return out
}

type harness struct {
	t       *testing.T
	e       *Engine
	a       *transport.InMemoryAdapter
	m       *terrain.Map
	now     time.Time
	clients []*testClient
}

func newHarness(t *testing.T) *harness {
	return newHarnessN(t, 1, 32)
}

func newHarnessWorkers(t *testing.T, workers int) *harness {
	return newHarnessN(t, workers, 32)
}

func newHarnessN(t *testing.T, workers, maxPlayers int) *harness {
	t.Helper()
	m := terrain.Generate(1)
	a := transport.NewInMemoryAdapter(workers)
	e := New(Config{MaxPlayers: maxPlayers, Workers: workers, HotspotSeed: 42}, m, a, nil)
	h := &harness{t: t, e: e, a: a, m: m, now: time.Unix(1_000_000, 0)}
	a.Tick(h.now)
	return h
}

func newHarnessRules(t *testing.T, rules Rules) *harness {
	t.Helper()
	m := terrain.Generate(1)
	a := transport.NewInMemoryAdapter(1)
	e := New(Config{MaxPlayers: 32, Workers: 1, HotspotSeed: 42}, m, a, rules)
	h := &harness{t: t, e: e, a: a, m: m, now: time.Unix(1_000_000, 0)}
	a.Tick(h.now)
	return h
}

func (h *harness) addClient() *testClient {
	i := len(h.clients)
	c := newTestClient(h.t, h.a, i%transport.MaxPorts, uint16(40000+i), uint64(i+1))
	c.hello()
	c.connect()
	h.clients = append(h.clients, c)
	return c
}

// step advances one tick and returns every frame sent, tagged by session.
func (h *harness) step() []gotFrame {
	h.e.StepTick(h.now)
	h.now = h.now.Add(50 * time.Millisecond)
	sent := takeOwned(h.a)
	frames := decodeSent(h.t, sent)
	for _, c := range h.clients {
		c.keepalive(sent)
	}
	return frames
}

// join handshakes a client, sends HELLO and runs the join tick.
func (h *harness) join(c *testClient) []gotFrame {
	c.send(protocol.AppendHelloFrame(nil, "panda"))
	return h.step()
}

func (h *harness) slot(c *testClient) int32 {
	h.t.Helper()
	s, ok := h.e.slotOf.get(c.session)
	if !ok {
		h.t.Fatalf("session %d has no slot", c.session)
	}
	return s
}

func framesFor(fs []gotFrame, session uint32) []gotFrame {
	out := fs[:0:0]
	for _, f := range fs {
		if f.session == session {
			out = append(out, f)
		}
	}
	return out
}

func opsOf(fs []gotFrame) []uint8 {
	out := make([]uint8, len(fs))
	for i, f := range fs {
		out[i] = f.op
	}
	return out
}

func findOp(fs []gotFrame, op uint8) (gotFrame, bool) {
	for _, f := range fs {
		if f.op == op {
			return f, true
		}
	}
	return gotFrame{}, false
}

func countOp(fs []gotFrame, op uint8) int {
	n := 0
	for _, f := range fs {
		if f.op == op {
			n++
		}
	}
	return n
}

func wantReject(t *testing.T, fs []gotFrame, op, reason uint8) {
	t.Helper()
	for _, f := range fs {
		if f.op == protocol.OpReject && len(f.payload) == 2 && f.payload[0] == op && f.payload[1] == reason {
			return
		}
	}
	t.Fatalf("no REJECT(%#x, %d); frames %v", op, reason, opsOf(fs))
}

func stateIDs(payload []byte) []uint32 {
	n := int(binary.LittleEndian.Uint16(payload[4:]))
	out := make([]uint32, n)
	for i := 0; i < n; i++ {
		out[i] = binary.LittleEndian.Uint32(payload[6+i*protocol.StateRecordSize:])
	}
	return out
}

func leaveIDs(payload []byte) []uint32 {
	n := int(binary.LittleEndian.Uint16(payload[4:]))
	out := make([]uint32, n)
	for i := 0; i < n; i++ {
		out[i] = binary.LittleEndian.Uint32(payload[6+i*4:])
	}
	return out
}

func stateHas(fs []gotFrame, id uint32) bool {
	for _, f := range fs {
		if f.op == protocol.OpState {
			for _, got := range stateIDs(f.payload) {
				if got == id {
					return true
				}
			}
		}
	}
	return false
}

// stateFlags returns the packed flags byte of id's record in the tick's STATE.
func stateFlags(fs []gotFrame, id uint32) (uint8, bool) {
	for _, f := range fs {
		if f.op != protocol.OpState {
			continue
		}
		n := int(binary.LittleEndian.Uint16(f.payload[4:]))
		for i := 0; i < n; i++ {
			off := 6 + i*protocol.StateRecordSize
			if binary.LittleEndian.Uint32(f.payload[off:]) == id {
				return f.payload[off+protocol.StateRecordSize-1], true
			}
		}
	}
	return 0, false
}

// infoBeforeState reports whether the tick carried an INFO for id before its
// first STATE record.
func infoBeforeState(fs []gotFrame, id uint32) bool {
	infoAt, stateAt := -1, -1
	for i, f := range fs {
		switch f.op {
		case protocol.OpInfo:
			if len(f.payload) >= 4 && binary.LittleEndian.Uint32(f.payload) == id {
				infoAt = i
			}
		case protocol.OpState:
			for _, got := range stateIDs(f.payload) {
				if got == id && stateAt < 0 {
					stateAt = i
				}
			}
		}
	}
	return infoAt >= 0 && stateAt > infoAt
}

func leaveHas(fs []gotFrame, id uint32) bool {
	for _, f := range fs {
		if f.op != protocol.OpLeave {
			continue
		}
		for _, got := range leaveIDs(f.payload) {
			if got == id {
				return true
			}
		}
	}
	return false
}

// stepUntilLeave runs at most farEvery ticks and returns the frames of the
// first tick that carries a LEAVE for id, plus how many ticks it took.
func stepUntilLeave(h *harness, session, id uint32) ([]gotFrame, int, bool) {
	h.t.Helper()
	for i := 1; i <= farEvery; i++ {
		if fs := framesFor(h.step(), session); leaveHas(fs, id) {
			return fs, i, true
		}
	}
	return nil, 0, false
}

// stepUntilInfo runs at most farEvery ticks and returns the frames of the
// first tick that carries an INFO for id.
func stepUntilInfo(h *harness, session, id uint32) ([]gotFrame, int, bool) {
	h.t.Helper()
	for i := 1; i <= farEvery; i++ {
		fs := framesFor(h.step(), session)
		for _, f := range fs {
			if f.op == protocol.OpInfo && len(f.payload) >= 4 && binary.LittleEndian.Uint32(f.payload) == id {
				return fs, i, true
			}
		}
	}
	return nil, 0, false
}

// stepOffCycle advances until the viewer's far-ring cycle is not due.
func stepOffCycle(h *harness, viewer int32) {
	h.t.Helper()
	for (h.e.tick+h.e.id[viewer])%farEvery == 0 {
		h.step()
	}
}

func centre(c, r int) (float32, float32) {
	return (float32(c) + 0.5) * terrain.CellSize, (float32(r) + 0.5) * terrain.CellSize
}

func findCell(m *terrain.Map, pred func(mask uint8) bool) (int, int, bool) {
	for r := 0; r < terrain.Grid; r++ {
		for c := 0; c < terrain.Grid; c++ {
			if pred(m.Mask(c, r)) {
				return c, r, true
			}
		}
	}
	return 0, 0, false
}

// ---------------------------------------------------------------- tests

func TestConfigWorkerDefault(t *testing.T) {
	got := Config{}.withDefaults().Workers
	want := min(max(1, runtime.NumCPU()), transport.MaxPorts)
	if got != want {
		t.Errorf("default Workers = %d, want %d", got, want)
	}
}

func TestJoinFlow(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	c.send(protocol.AppendHelloFrame(nil, "panda"))
	frames := framesFor(h.step(), c.session)
	if len(frames) != 3 || frames[0].op != protocol.OpWelcome || frames[1].op != protocol.OpHotspot || frames[2].op != protocol.OpTickEnd {
		t.Fatalf("join frames = %v, want [WELCOME HOTSPOT TICK_END]", opsOf(frames))
	}
	w := frames[0].payload
	id := binary.LittleEndian.Uint32(w[0:])
	tick := binary.LittleEndian.Uint32(w[4:])
	x := math.Float32frombits(binary.LittleEndian.Uint32(w[8:]))
	y := math.Float32frombits(binary.LittleEndian.Uint32(w[12:]))
	if id != h.e.id[h.slot(c)] || tick != 0 {
		t.Fatalf("WELCOME id %d tick %d", id, tick)
	}
	if id == 0 {
		t.Fatal("first player id must be non-zero")
	}
	if !h.m.Allows(x, y, 0) {
		t.Fatalf("spawn (%v, %v) is not on layer-0 ground", x, y)
	}
	hp := frames[1].payload
	hx := math.Float32frombits(binary.LittleEndian.Uint32(hp[4:]))
	hy := math.Float32frombits(binary.LittleEndian.Uint32(hp[8:]))
	wantX, wantY := h.m.HotspotAt(42, 0)
	if hx != wantX || hy != wantY {
		t.Fatalf("HOTSPOT = (%v, %v), want (%v, %v)", hx, hy, wantX, wantY)
	}

	// An idle tick sends only TICK_END.
	if fs := framesFor(h.step(), c.session); len(fs) != 1 || fs[0].op != protocol.OpTickEnd {
		t.Fatalf("idle tick frames = %v, want [TICK_END]", opsOf(fs))
	}
}

func TestRunStopsOnContext(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := h.e.Run(ctx); err != context.Canceled {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
}

// tickSignalRules counts OnTick calls and signals the second one, so a test
// sees Run actually ticking without reading e.tick while Run owns it.
type tickSignalRules struct {
	ticks int
	two   chan struct{}
}

func (r *tickSignalRules) OnPlayerJoin(ctx TickContext, p *PlayerExt) {}

func (r *tickSignalRules) OnUseReward(ctx TickContext, p *PlayerExt, outcome uint16, reward uint64) {}

func (r *tickSignalRules) HandleExtension(ctx TickContext, p *PlayerExt, opcode uint8, payload []byte) {
}

func (r *tickSignalRules) OnTick(ctx TickContext) {
	r.ticks++
	if r.ticks == 2 {
		r.two <- struct{}{}
	}
}

// TestRunStopsMidRun ticks fast (100 Hz) until the second OnTick, then
// cancels: Run must have ticked at least twice, return promptly, and stop
// ticking (a leaked timer would fire without an owner).
func TestRunStopsMidRun(t *testing.T) {
	m := terrain.Generate(1)
	a := transport.NewInMemoryAdapter(1)
	rules := &tickSignalRules{two: make(chan struct{}, 1)}
	e := New(Config{MaxPlayers: 32, Workers: 1, HotspotSeed: 42, TickRate: 100}, m, a, rules)
	a.Tick(time.Unix(1_000_000, 0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	select {
	case <-rules.two:
	case <-time.After(5 * time.Second):
		t.Fatal("Run never reached its second tick")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if rules.ticks < 2 {
		t.Fatalf("ticks = %d, want >= 2", rules.ticks)
	}
	ticks := e.Tick()
	time.Sleep(30 * time.Millisecond) // 3 ticks at 100 Hz
	if e.Tick() != ticks {
		t.Fatal("engine kept ticking after Run returned")
	}
}

// TestCatchUpTickSchedule pins the absolute-deadline maths: a slow tick is
// caught up on the next iteration, so 100 late ticks still land on the grid.
func TestCatchUpTickSchedule(t *testing.T) {
	const period = 50 * time.Millisecond
	start := time.Unix(1_000_000, 0)
	next := nextTick(start, period, start.Add(150*time.Millisecond))
	if want := start.Add(period); !next.Equal(want) {
		t.Fatalf("after a 150ms tick next = +%v, want +%v", next.Sub(start), want.Sub(start))
	}
	next = start
	for i := 1; i <= 100; i++ {
		next = nextTick(next, period, next.Add(10*time.Millisecond))
	}
	if want := start.Add(100 * period); !next.Equal(want) {
		t.Fatalf("after 100 late ticks next = +%v, want +%v (schedule drift)", next.Sub(start), want.Sub(start))
	}
	// More than a second behind cannot be caught up: reset to now.
	behind := start.Add(2 * time.Second)
	if got := nextTick(start, period, behind); !got.Equal(behind) {
		t.Fatalf("2s behind: next = %v, want now %v", got, behind)
	}
}

func TestMoveBeforeHelloDropsSession(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	c.send(protocol.AppendMove(nil, 1, 1, 0))
	h.e.StepTick(h.now)
	sent := takeOwned(h.a)
	if _, ok := h.e.slotOf.get(c.session); ok {
		t.Fatal("session without HELLO was not dropped")
	}
	found := false
	for _, dg := range sent {
		if _, err := protocol.DecodeBye(dg); err == nil {
			found = true
		}
	}
	if !found {
		t.Fatal("no BYE for a session that sent MOVE before HELLO")
	}
}

func TestVisibilityNearEveryTick(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 1030, 1000 // 30 units: near

	idB := h.e.id[sb]
	infoSeen := 0
	for i := 0; i < 6; i++ {
		fs := framesFor(h.step(), a.session)
		if !stateHas(fs, idB) {
			t.Fatalf("tick %d: near player not in STATE every tick", i)
		}
		infoSeen += countOp(fs, protocol.OpInfo)
		if i == 0 {
			if len(fs) == 0 || fs[0].op != protocol.OpInfo {
				t.Fatalf("tick 0 frames %v, want INFO before first STATE", opsOf(fs))
			}
		}
	}
	if infoSeen != 1 {
		t.Fatalf("INFO sent %d times, want exactly once on entry", infoSeen)
	}
}

// TestNearOnlyStampSkip runs the partitioned multi-worker path through
// off-cycle ticks: a new near entrant still needs INFO, an existing near player
// stays visible without one, and the full-cycle leave pass still drops a
// player that moves beyond the keep radius.
func TestNearOnlyStampSkip(t *testing.T) {
	h := newHarnessWorkers(t, 4)
	defer h.e.Close()
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	idB := h.e.id[sb]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 9000, 9000

	stepOffCycle(h, sa)
	h.e.x[sb], h.e.y[sb] = 1030, 1000
	if fs := framesFor(h.step(), a.session); !infoBeforeState(fs, idB) || !stateHas(fs, idB) {
		t.Fatalf("off-cycle near entry without INFO before STATE: %v", opsOf(fs))
	}

	// Two cycles parked near: STATE every tick, INFO only on entry, no LEAVE.
	infoSeen := 0
	for i := 0; i < 2*farEvery; i++ {
		fs := framesFor(h.step(), a.session)
		if !stateHas(fs, idB) {
			t.Fatalf("tick %d: near player missing from STATE", h.e.tick-1)
		}
		if leaveHas(fs, idB) {
			t.Fatalf("tick %d: near player left view", h.e.tick-1)
		}
		infoSeen += countOp(fs, protocol.OpInfo)
	}
	if infoSeen != 0 {
		t.Fatalf("INFO sent %d more times while parked near", infoSeen)
	}

	h.e.x[sb] = 1200 // beyond the 151-unit keep radius
	fs, _, ok := stepUntilLeave(h, a.session, idB)
	if !ok {
		t.Fatal("no LEAVE after leaving the keep radius")
	}
	if stateHas(fs, idB) {
		t.Fatal("LEAVE tick still carries STATE")
	}
}

func TestVisibilityFarStagger(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 1100, 1000 // 100 units: far ring

	idA, idB := h.e.id[sa], h.e.id[sb]
	entry := -1
	for i := 0; i < 12; i++ {
		tick := h.e.tick
		fs := framesFor(h.step(), a.session)
		// Far STATE rides the viewer's own 4-tick cycle, not the target's.
		due := (tick+idA)%farEvery == 0
		if got := stateHas(fs, idB); got != due {
			t.Fatalf("tick %d (viewer id %d): far STATE sent = %v, want %v", tick, idA, got, due)
		}
		if due {
			if entry < 0 {
				entry = int(tick)
				if !infoBeforeState(fs, idB) {
					t.Fatalf("tick %d: far entry without INFO before STATE: %v", tick, opsOf(fs))
				}
			}
			continue
		}
		if countOp(fs, protocol.OpInfo) != 0 {
			t.Fatalf("tick %d: INFO on an off-cycle far tick: %v", tick, opsOf(fs))
		}
	}
	if entry < 0 {
		t.Fatal("far player never entered view")
	}
}

func TestVisibilityNearEntryOffCycle(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 9000, 9000 // far while we pick an off-cycle tick
	idA, idB := h.e.id[sa], h.e.id[sb]

	stepOffCycle(h, sa)
	if (h.e.tick+idA)%farEvery == 0 {
		t.Fatal("not an off-cycle tick")
	}

	h.e.x[sb], h.e.y[sb] = 1030, 1000 // 30 units: near
	tick := h.e.tick
	fs := framesFor(h.step(), a.session)
	if (tick+idA)%farEvery == 0 {
		t.Fatal("entry tick is a far cycle tick")
	}
	if !infoBeforeState(fs, idB) || !stateHas(fs, idB) {
		t.Fatalf("off-cycle near entry without INFO before STATE: %v", opsOf(fs))
	}
	if !visHas(h.e.vis[sa], idB) {
		t.Fatal("near entrant missing from vis")
	}

	// Near players stay on the 20 Hz lane across the cycle, with one INFO.
	for i := 0; i < farEvery; i++ {
		fs := framesFor(h.step(), a.session)
		if !stateHas(fs, idB) {
			t.Fatalf("tick %d: near player missing from STATE", h.e.tick-1)
		}
		if countOp(fs, protocol.OpInfo) != 0 {
			t.Fatalf("tick %d: duplicate INFO for a visible near player", h.e.tick-1)
		}
	}
}

// TestInteriorCellUnseenAtEntryEdgeFullCycle puts an unseen player just past
// the 150-unit entry radius inside a cell the interior test could over-claim:
// a full-cycle scan must still send neither INFO nor STATE.
func TestInteriorCellUnseenAtEntryEdgeFullCycle(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 9000, 9000
	idA, idB := h.e.id[sa], h.e.id[sb]

	for (h.e.tick+idA)%farEvery != 0 {
		h.step()
	}
	h.e.x[sb], h.e.y[sb] = 1149, 1024 // 150.9 units: past the entry radius
	tick := h.e.tick
	fs := framesFor(h.step(), a.session)
	if (tick+idA)%farEvery != 0 {
		t.Fatal("not a full-cycle tick")
	}
	if stateHas(fs, idB) || countOp(fs, protocol.OpInfo) != 0 {
		t.Fatalf("unseen player at 150.9 units entered: %v", opsOf(fs))
	}
}

// TestInteriorCellBoundaryOffCycle pins the near-ring boundary: a new entrant
// at 33.9 units is announced, the viewer is excluded from its own STATE, and
// a player at 54.6 units stays out of the off-cycle snapshot.
func TestInteriorCellBoundaryOffCycle(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	c := h.addClient()
	h.join(a)
	h.join(b)
	h.join(c)
	sa, sb, sc := h.slot(a), h.slot(b), h.slot(c)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 9000, 9000
	h.e.x[sc], h.e.y[sc] = 9000, 9000
	idA, idB, idC := h.e.id[sa], h.e.id[sb], h.e.id[sc]

	stepOffCycle(h, sa)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.x[sb], h.e.y[sb] = 1024, 1024 // 33.9 units: new near entrant
	h.e.x[sc], h.e.y[sc] = 1049, 1024 // 54.6 units: outside the 50 near ring
	tick := h.e.tick
	fs := framesFor(h.step(), a.session)
	if (tick+idA)%farEvery == 0 {
		t.Fatal("expected an off-cycle tick")
	}
	if !infoBeforeState(fs, idB) || !stateHas(fs, idB) {
		t.Fatalf("new near entrant without INFO before STATE: %v", opsOf(fs))
	}
	if stateHas(fs, idA) {
		t.Fatal("viewer appeared in its own STATE")
	}
	if stateHas(fs, idC) {
		t.Fatalf("player at 54.6 units appeared in the off-cycle STATE: %v", opsOf(fs))
	}
}

// emoteExpireRules clears every emote once ctx.Tick reaches at, like game
// emote expiry running in OnTick.
type emoteExpireRules struct{ at uint32 }

func (r *emoteExpireRules) OnPlayerJoin(TickContext, *PlayerExt) {}

func (r *emoteExpireRules) OnUseReward(TickContext, *PlayerExt, uint16, uint64) {}

func (r *emoteExpireRules) HandleExtension(TickContext, *PlayerExt, uint8, []byte) {}

func (r *emoteExpireRules) OnTick(ctx TickContext) {
	if ctx.Tick < r.at {
		return
	}
	for i := range ctx.Players {
		ctx.Players[i].Emote = 0
	}
}

// TestEmoteExpiryClearsStateFlags checks the tick that expires an emote: the
// nearby viewer's STATE must already carry the cleared flags, not the stale
// record encoded before Rules.OnTick.
func TestEmoteExpiryClearsStateFlags(t *testing.T) {
	rules := &emoteExpireRules{}
	h := newHarnessRules(t, rules)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 1010, 1000
	idB := h.e.id[sb]

	h.e.emote[sb] = 3
	h.e.flags[sb] = protocol.PackFlags(h.e.layer[sb], h.e.hat[sb], 3)
	rules.at = h.e.tick + 1

	// Before expiry the record carries the emote.
	fs := framesFor(h.step(), a.session)
	flags, ok := stateFlags(fs, idB)
	if !ok {
		t.Fatalf("no STATE for the emoting player: %v", opsOf(fs))
	}
	_, _, emote := protocol.UnpackFlags(flags)
	if emote != 3 {
		t.Fatalf("pre-expiry emote = %d, want 3", emote)
	}

	// On the expiry tick the same tick's STATE is already cleared.
	tick := h.e.tick
	fs = framesFor(h.step(), a.session)
	if tick != rules.at {
		t.Fatalf("expiry tick = %d, want %d", tick, rules.at)
	}
	flags, ok = stateFlags(fs, idB)
	if !ok {
		t.Fatalf("no STATE for the expiring player: %v", opsOf(fs))
	}
	_, _, emote = protocol.UnpackFlags(flags)
	if emote != 0 {
		t.Fatalf("expiry tick STATE emote = %d, want 0", emote)
	}
}

// TestVisibilitySlotReuseBetweenCycles disconnects a visible player on an
// off-cycle tick and hands its slot to a new near player. The old id must
// LEAVE within the cycle, the new one must precede its first STATE with INFO,
// and the off-cycle entry must not be announced twice.
func TestVisibilitySlotReuseBetweenCycles(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 1030, 1000
	idA, idB := h.e.id[sa], h.e.id[sb]

	h.step() // b near: visible every tick
	if !visHas(h.e.vis[sa], idB) {
		t.Fatal("near player not visible")
	}

	stepOffCycle(h, sa)
	b.inject(protocol.AppendBye(nil, b.session))
	fs := framesFor(h.step(), a.session)
	if (h.e.tick-1+idA)%farEvery == 0 {
		t.Fatal("disconnect tick is a cycle tick")
	}
	if stateHas(fs, idB) || leaveHas(fs, idB) {
		t.Fatalf("disconnect on an off-cycle tick touched the old entry: %v", opsOf(fs))
	}
	if !visHas(h.e.vis[sa], idB) {
		t.Fatal("old entry dropped before the cycle tick")
	}

	c := h.addClient()
	jf := framesFor(h.join(c), a.session) // join tick at the spawn position
	if got := h.slot(c); got != sb {
		t.Fatalf("reused slot %d, want %d", got, sb)
	}
	idC := h.e.id[sb]
	if stateHas(jf, idB) {
		t.Fatal("stale STATE for the previous slot owner")
	}
	steps, left, entered := 1, leaveHas(jf, idB), false
	h.e.x[sb], h.e.y[sb] = 1040, 1000 // near a
	for steps < farEvery && !(left && entered) {
		steps++
		fs = framesFor(h.step(), a.session)
		if stateHas(fs, idB) {
			t.Fatal("stale STATE for the previous slot owner")
		}
		left = left || leaveHas(fs, idB)
		if !entered && stateHas(fs, idC) {
			entered = true
			if !infoBeforeState(fs, idC) {
				t.Fatalf("new slot owner entered without INFO before STATE: %v", opsOf(fs))
			}
		} else if entered && countOp(fs, protocol.OpInfo) != 0 {
			t.Fatalf("duplicate INFO for the new slot owner: %v", opsOf(fs))
		}
	}
	if !left || !entered {
		t.Fatalf("after %d ticks: old left %v, new visible %v", steps, left, entered)
	}
}

func TestVisibilityLeaveBeyondAndDisconnect(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 1020, 1000

	idA, idB := h.e.id[sa], h.e.id[sb]
	h.step() // enter view

	// Beyond the 151-unit keep radius: LEAVE on each viewer's cycle tick,
	// within farEvery ticks, and never a stale STATE in between.
	h.e.x[sb] = 1200
	leftA, leftB := false, false
	for i := 0; i < farEvery; i++ {
		fs := h.step()
		fa, fb := framesFor(fs, a.session), framesFor(fs, b.session)
		if stateHas(fa, idB) || stateHas(fb, idA) {
			t.Fatalf("tick %d: stale STATE at distance 200", h.e.tick-1)
		}
		leftA = leftA || leaveHas(fa, idB)
		leftB = leftB || leaveHas(fb, idA)
	}
	if !leftA || !leftB {
		t.Fatalf("LEAVE not sent within %d ticks: viewer a %v, viewer b %v", farEvery, leftA, leftB)
	}
	if visHas(h.e.vis[sa], idB) || visHas(h.e.vis[sb], idA) {
		t.Fatal("vis still holds a player beyond 151")
	}

	// Back in view, then disconnect: LEAVE again within the cycle.
	h.e.x[sb] = 1020
	h.step()
	b.inject(protocol.AppendBye(nil, b.session))
	first := framesFor(h.step(), a.session)
	if _, ok := h.e.slotOf.get(b.session); ok {
		t.Fatal("disconnected session still mapped")
	}
	if !leaveHas(first, idB) {
		if _, _, ok := stepUntilLeave(h, a.session, idB); !ok {
			t.Fatalf("no LEAVE on disconnect within %d ticks", farEvery)
		}
	}
}

func TestMovementParity(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)
	s := h.slot(c)
	h.e.x[s], h.e.y[s] = 5000, 5000
	h.e.dx[s], h.e.dy[s] = 0, 0

	c.send(protocol.AppendMove(nil, 9, 3, 4))
	dx, dy := unitDir(3, 4)
	if dx != 0.6 || dy != 0.8 {
		t.Fatalf("unitDir(3,4) = (%v, %v), want (0.6, 0.8)", dx, dy)
	}

	wantX, wantY := float32(5000), float32(5000)
	for i := 0; i < 10; i++ {
		wantX, wantY = h.m.Step(wantX, wantY, dx, dy, 0)
		fs := framesFor(h.step(), c.session)
		te, ok := findOp(fs, protocol.OpTickEnd)
		if !ok {
			t.Fatalf("tick %d: no TICK_END", i)
		}
		if got := binary.LittleEndian.Uint32(te.payload[4:]); got != 9 {
			t.Fatalf("TICK_END lastMoveSeq = %d, want 9", got)
		}
		gotX := math.Float32frombits(binary.LittleEndian.Uint32(te.payload[8:]))
		gotY := math.Float32frombits(binary.LittleEndian.Uint32(te.payload[12:]))
		if h.e.x[s] != wantX || h.e.y[s] != wantY || gotX != wantX || gotY != wantY {
			t.Fatalf("tick %d: pos (%v, %v) / TICK_END (%v, %v), want (%v, %v)",
				i, h.e.x[s], h.e.y[s], gotX, gotY, wantX, wantY)
		}
	}

	// Edge clamp and stop.
	h.e.x[s], h.e.y[s] = 9999, 5000
	c.send(protocol.AppendMove(nil, 10, 1, 0))
	h.step()
	if h.e.x[s] != 10000 {
		t.Fatalf("x = %v at the world edge, want 10000", h.e.x[s])
	}
	c.send(protocol.AppendMove(nil, 11, 0, 0))
	h.step()
	stopX, stopY := h.e.x[s], h.e.y[s]
	h.step()
	if h.e.x[s] != stopX || h.e.y[s] != stopY {
		t.Fatal("MOVE 0,0 did not stop the player")
	}
}

func TestCleanName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"panda", "panda"},
		{"  trash panda  ", "trash panda"},
		{"bad!name?", "badname"},
		{"", "raccoon7"},
		{"   ", "raccoon7"},
		{"sixteen bytes ok", "sixteen bytes ok"}, // 16 bytes
		{"this name is far too long", "raccoon7"},
	}
	for _, tc := range cases {
		payload := append([]byte{byte(len(tc.in))}, tc.in...)
		if got := cleanName(payload, 7); got != tc.want {
			t.Errorf("cleanName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestUnitDirEdges(t *testing.T) {
	cases := []struct {
		dx, dy float32
		wx, wy float32
	}{
		{0, 0, 0, 0},
		{1, 0, 1, 0},
		{0, -2, 0, -1},
		{float32(math.Inf(1)), 0, 0, 0},
		{float32(math.NaN()), 1, 0, 0},
		{1e-8, 0, 0, 0},
	}
	for _, tc := range cases {
		x, y := unitDir(tc.dx, tc.dy)
		if x != tc.wx || y != tc.wy {
			t.Errorf("unitDir(%v, %v) = (%v, %v), want (%v, %v)", tc.dx, tc.dy, x, y, tc.wx, tc.wy)
		}
	}
}

func TestUseCooldownRewardAndBalance(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)
	s := h.slot(c)

	c.send(protocol.AppendUse(nil, 7))
	fs := framesFor(h.step(), c.session)
	res, ok := findOp(fs, protocol.OpResult)
	if !ok {
		t.Fatalf("no RESULT: %v", opsOf(fs))
	}
	seq := binary.LittleEndian.Uint32(res.payload[0:])
	outcome := binary.LittleEndian.Uint16(res.payload[4:])
	balance := binary.LittleEndian.Uint64(res.payload[6:])
	if seq != 7 {
		t.Fatalf("RESULT seq = %d, want 7", seq)
	}
	if outcome >= uint16(len(useWeights)) {
		t.Fatalf("outcome %d out of table", outcome)
	}
	if balance != useRewards[outcome] || h.e.balance[s] != balance {
		t.Fatalf("balance %d (engine %d), want reward %d", balance, h.e.balance[s], useRewards[outcome])
	}

	// On cooldown for the next 19 ticks.
	for i := 1; i < useCooldown; i++ {
		c.send(protocol.AppendUse(nil, uint32(100+i)))
		fs := framesFor(h.step(), c.session)
		wantReject(t, fs, protocol.OpUse, rejectTooSoon)
		if countOp(fs, protocol.OpResult) != 0 {
			t.Fatalf("tick %d: RESULT inside the cooldown", i)
		}
	}
	// Exactly 20 ticks later it is accepted again.
	c.send(protocol.AppendUse(nil, 99))
	fs = framesFor(h.step(), c.session)
	res, ok = findOp(fs, protocol.OpResult)
	if !ok {
		t.Fatalf("no RESULT after the cooldown: %v", opsOf(fs))
	}
	outcome2 := binary.LittleEndian.Uint16(res.payload[4:])
	balance2 := binary.LittleEndian.Uint64(res.payload[6:])
	if balance2 != balance+useRewards[outcome2] || h.e.balance[s] != balance2 {
		t.Fatalf("balance after second use = %d, want %d", balance2, balance+useRewards[outcome2])
	}
	if h.e.balance[s] < balance {
		t.Fatal("Core Balance decreased")
	}
}

func TestUseOddsTable(t *testing.T) {
	rng := terrain.SplitMix64{State: 12345}
	const draws = 200000
	counts := make([]int, len(useWeights))
	for i := 0; i < draws; i++ {
		outcome, reward := rollUse(rng.Below(useTotalWeight))
		if reward != useRewards[outcome] {
			t.Fatalf("outcome %d got reward %d, want %d", outcome, reward, useRewards[outcome])
		}
		counts[outcome]++
	}
	for i, w := range useWeights {
		p := float64(w) / useTotalWeight
		want := p * draws
		sigma := math.Sqrt(draws * p * (1 - p))
		if math.Abs(float64(counts[i])-want) > 5*sigma {
			t.Errorf("outcome %d: %d draws, want %.0f ± %.0f", i, counts[i], want, 5*sigma)
		}
	}
}

func TestLayerRules(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)
	s := h.slot(c)

	only0C, only0R, ok := findCell(h.m, func(mask uint8) bool { return mask == 1 })
	if !ok {
		t.Fatal("no layer-0-only cell")
	}
	x, y := centre(only0C, only0R)
	h.e.x[s], h.e.y[s] = x, y
	c.send(protocol.AppendLayer(nil, 1, 1))
	wantReject(t, framesFor(h.step(), c.session), protocol.OpLayer, rejectLayer)

	lockedC, lockedR, ok := findCell(h.m, func(mask uint8) bool { return mask&5 == 5 }) // manhole: layers 0+2
	if !ok {
		t.Fatal("no manhole cell")
	}
	x, y = centre(lockedC, lockedR)
	h.e.x[s], h.e.y[s] = x, y
	c.send(protocol.AppendLayer(nil, 2, 2))
	wantReject(t, framesFor(h.step(), c.session), protocol.OpLayer, rejectLayerLocked)

	hedgeC, hedgeR, ok := findCell(h.m, func(mask uint8) bool { return mask&2 != 0 })
	if !ok {
		t.Fatal("no hedge cell")
	}
	x, y = centre(hedgeC, hedgeR)
	h.e.x[s], h.e.y[s] = x, y
	c.send(protocol.AppendLayer(nil, 3, 1))
	fs := framesFor(h.step(), c.session)
	if countOp(fs, protocol.OpReject) != 0 || h.e.layer[s] != 1 {
		t.Fatalf("free layer switch failed: layer %d frames %v", h.e.layer[s], opsOf(fs))
	}
	te, _ := findOp(fs, protocol.OpTickEnd)
	if te.payload[17] != 1 {
		t.Fatalf("TICK_END layer = %d, want 1", te.payload[17])
	}

	// Same layer again is a no-op.
	c.send(protocol.AppendLayer(nil, 4, 1))
	fs = framesFor(h.step(), c.session)
	if countOp(fs, protocol.OpReject) != 0 {
		t.Fatalf("same-layer LAYER rejected: %v", opsOf(fs))
	}
}

func TestLayerAppliedBeforeMovement(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)
	s := h.slot(c)
	h.e.dx[s], h.e.dy[s] = 0, 0

	// A park rim cell (layers 0+1) whose east neighbour is hedge-only (layer 1).
	found := false
	var cx, cy int
	for r := 0; r < terrain.Grid && !found; r++ {
		for col := 0; col < terrain.Grid-1; col++ {
			if h.m.Mask(col, r)&3 == 3 && h.m.Mask(col+1, r)&1 == 0 && h.m.Mask(col+1, r)&2 != 0 {
				cx, cy, found = col, r, true
				break
			}
		}
	}
	if !found {
		t.Fatal("no rim cell next to hedge-only cell")
	}
	x := float32(cx+1)*terrain.CellSize - 1
	y := (float32(cy) + 0.5) * terrain.CellSize
	h.e.x[s], h.e.y[s] = x, y

	// Without the switch layer 0 cannot enter the hedge: no move.
	c.send(protocol.AppendMove(nil, 1, 1, 0))
	h.step()
	if h.e.x[s] != x {
		t.Fatalf("layer 0 moved into the hedge: x = %v, want %v", h.e.x[s], x)
	}

	// MOVE then LAYER in the same tick: the switch applies before movement.
	h.e.x[s], h.e.y[s] = x, y
	c.send(protocol.AppendMove(nil, 2, 1, 0), protocol.AppendLayer(nil, 3, 1))
	h.step()
	wantX, wantY := h.m.Step(x, y, 1, 0, 1)
	if h.e.x[s] != wantX || h.e.y[s] != wantY || h.e.x[s] == x {
		t.Fatalf("after LAYER+MOVE pos = (%v, %v), want (%v, %v)", h.e.x[s], h.e.y[s], wantX, wantY)
	}
	if h.e.layer[s] != 1 {
		t.Fatalf("layer = %d, want 1", h.e.layer[s])
	}
}

func TestHotspotBroadcastAt1200(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)

	wantX, wantY := h.m.HotspotAt(42, 1)
	found := false
	for i := 0; i < hotspotEvery+5 && !found; i++ {
		for _, f := range framesFor(h.step(), c.session) {
			if f.op != protocol.OpHotspot {
				continue
			}
			tick := binary.LittleEndian.Uint32(f.payload[0:])
			x := math.Float32frombits(binary.LittleEndian.Uint32(f.payload[4:]))
			y := math.Float32frombits(binary.LittleEndian.Uint32(f.payload[8:]))
			radius := math.Float32frombits(binary.LittleEndian.Uint32(f.payload[12:]))
			if tick == hotspotEvery {
				if x != wantX || y != wantY || radius != hotspotRadius {
					t.Fatalf("HOTSPOT(1200) = (%v, %v, %v), want (%v, %v, %v)", x, y, radius, wantX, wantY, hotspotRadius)
				}
				found = true
			}
		}
	}
	if !found {
		t.Fatal("no HOTSPOT broadcast at tick 1200")
	}
}

func TestJoinOnHotspotJumpTickSendsOnePosition(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)
	// Jump straight to the first boundary tick: hotPeriod is still 0, exactly
	// the state a fresh engine is in when tick 1200 arrives.
	h.e.tick = hotspotEvery
	d := h.addClient()
	fs := h.join(d)
	wantX, wantY := h.m.HotspotAt(42, 1)

	hotspots := func(frames []gotFrame) []gotFrame {
		var out []gotFrame
		for _, f := range frames {
			if f.op == protocol.OpHotspot {
				out = append(out, f)
			}
		}
		return out
	}
	got := hotspots(framesFor(fs, d.session))
	if len(got) != 1 {
		t.Fatalf("new join on tick 1200 got %d HOTSPOT frames, want 1", len(got))
	}
	if tick := binary.LittleEndian.Uint32(got[0].payload[0:]); tick != hotspotEvery {
		t.Fatalf("HOTSPOT tick = %d, want %d", tick, hotspotEvery)
	}
	x := math.Float32frombits(binary.LittleEndian.Uint32(got[0].payload[4:]))
	y := math.Float32frombits(binary.LittleEndian.Uint32(got[0].payload[8:]))
	if x != wantX || y != wantY {
		t.Fatalf("HOTSPOT = (%v, %v), want the new position (%v, %v)", x, y, wantX, wantY)
	}
	// Already-joined players hear about the jump exactly once.
	if n := len(hotspots(framesFor(fs, c.session))); n != 1 {
		t.Fatalf("joined player got %d HOTSPOT frames on the jump tick, want 1", n)
	}
}

func TestParallelFanout(t *testing.T) {
	h := newHarnessWorkers(t, 4)
	defer h.e.Close()
	const n = 8
	cs := make([]*testClient, n)
	for i := range cs {
		cs[i] = h.addClient()
		h.join(cs[i])
	}
	// Cluster half of them, scatter the rest.
	for i, c := range cs {
		s := h.slot(c)
		if i < 4 {
			h.e.x[s], h.e.y[s] = 2000+float32(i)*20, 2000
		} else {
			h.e.x[s], h.e.y[s] = float32(i)*1000, 5000
		}
		h.e.vis[s] = h.e.vis[s][:0]
	}
	for tick := 0; tick < 8; tick++ {
		fs := h.step()
		for _, c := range cs {
			if countOp(framesFor(fs, c.session), protocol.OpTickEnd) != 1 {
				t.Fatalf("tick %d: client %d missing its TICK_END", tick, c.session)
			}
		}
	}
	// The clustered near players all see each other.
	id := h.e.id[h.slot(cs[0])]
	fs := framesFor(h.step(), cs[0].session)
	if !stateHas(fs, h.e.id[h.slot(cs[1])]) {
		t.Fatalf("near player %d missing from STATE: %v", id, opsOf(fs))
	}
}

type recordRules struct {
	joins, uses, ticks int
	extOp              uint8
	extPayload         []byte
}

func (r *recordRules) OnPlayerJoin(ctx TickContext, p *PlayerExt) {
	r.joins++
	p.UnlockedLayerMask |= 4
}

func (r *recordRules) OnUseReward(ctx TickContext, p *PlayerExt, outcome uint16, reward uint64) {
	r.uses++
	p.Caps += 1000
}

func (r *recordRules) HandleExtension(ctx TickContext, p *PlayerExt, opcode uint8, payload []byte) {
	r.extOp = opcode
	r.extPayload = append(r.extPayload[:0], payload...)
}

func (r *recordRules) OnTick(ctx TickContext) { r.ticks++ }

func TestRulesSeam(t *testing.T) {
	m := terrain.Generate(1)
	a := transport.NewInMemoryAdapter(1)
	rules := &recordRules{}
	e := New(Config{MaxPlayers: 8, Workers: 1, HotspotSeed: 7}, m, a, rules)
	h := &harness{t: t, e: e, a: a, m: m, now: time.Unix(1_000_000, 0)}
	a.Tick(h.now)
	c := h.addClient()
	h.join(c)

	s := h.slot(c)
	if rules.joins != 1 {
		t.Fatalf("OnPlayerJoin calls = %d, want 1", rules.joins)
	}
	if e.unlocked[s]&4 == 0 {
		t.Fatal("Rules' unlocked layer was not copied back")
	}
	if rules.ticks == 0 {
		t.Fatal("OnTick was never called")
	}

	c.send(protocol.AppendShopBuy(nil, 1, 2))
	h.step()
	if rules.extOp != protocol.ExtShopBuy || !bytes.Equal(rules.extPayload, []byte{1, 2}) {
		t.Fatalf("extension = %#x %v", rules.extOp, rules.extPayload)
	}

	c.send(protocol.AppendUse(nil, 1))
	h.step()
	if rules.uses != 1 {
		t.Fatalf("OnUseReward calls = %d, want 1", rules.uses)
	}
	if e.caps[s] != 1000 {
		t.Fatalf("caps = %d, want exactly the rules bonus (no double credit)", e.caps[s])
	}
}

func TestExtHost(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	c := h.addClient()
	h.join(a)
	h.join(b)
	h.join(c)
	sa, sb, sc := h.slot(a), h.slot(b), h.slot(c)
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	h.e.x[sb], h.e.y[sb] = 1150, 1000 // exactly 150 units: inside
	h.e.x[sc], h.e.y[sc] = 1151, 1000 // 151 units: outside

	frame := protocol.AppendChatEvt(nil, h.e.id[sa], "hi")

	// Send and BroadcastAll hit the reliable lane immediately.
	h.e.Send(int(sc), frame)
	h.e.Send(int(h.e.nextSlot), frame) // not joined: dropped
	h.e.BroadcastAll(frame)
	if got := bytes.Count(h.e.rel[sc], frame); got != 2 {
		t.Fatalf("player got the frame %d times, want 2 (Send + BroadcastAll)", got)
	}

	// Broadcast is queued and delivered over the grid on the next tick.
	h.e.Broadcast(1000, 1000, 150, frame)
	fs := h.step()
	for _, tc := range []struct {
		c    *testClient
		want int
	}{{a, 1}, {b, 1}, {c, 0}} {
		if got := countOp(framesFor(fs, tc.c.session), protocol.ExtChatEvt); got != tc.want {
			t.Fatalf("session %d got %d broadcast frames, want %d", tc.c.session, got, tc.want)
		}
	}
}

func visHas(vis []uint64, id uint32) bool {
	for _, p := range vis {
		if uint32(p>>32) == id {
			return true
		}
	}
	return false
}

func TestDuplicateHello(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)
	c.send(protocol.AppendHelloFrame(nil, "again"))
	wantReject(t, framesFor(h.step(), c.session), protocol.OpHello, rejectBadState)
}

func TestMaxPlayersFull(t *testing.T) {
	h := newHarnessN(t, 1, 1)
	a := h.addClient()
	b := h.addClient()
	fs := h.join(a)
	if _, ok := h.e.slotOf.get(b.session); ok {
		t.Fatal("a session beyond MaxPlayers was kept")
	}
	if len(framesFor(fs, b.session)) != 0 {
		t.Fatal("a session beyond MaxPlayers got frames")
	}
	if _, ok := h.e.slotOf.get(a.session); !ok {
		t.Fatal("the first session was lost")
	}
}

func TestSlotReuseAfterDisconnect(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	h.join(a)
	sa := h.slot(a)
	a.inject(protocol.AppendBye(nil, a.session))
	h.step()
	if _, ok := h.e.slotOf.get(a.session); ok {
		t.Fatal("disconnected session still mapped")
	}
	b := h.addClient()
	fs := h.join(b)
	sb := h.slot(b)
	if sb != sa {
		t.Fatalf("reused slot = %d, want %d", sb, sa)
	}
	if _, ok := findOp(framesFor(fs, b.session), protocol.OpWelcome); !ok {
		t.Fatal("new player on a reused slot got no WELCOME")
	}
}

func TestSlotTableCollisionDelete(t *testing.T) {
	tbl := newSlotTable(16) // mask 31
	byHome := make(map[uint32][]uint32)
	for k := uint32(1); k <= 256; k++ {
		byHome[tbl.home(k)] = append(byHome[tbl.home(k)], k)
	}
	var keys []uint32
	for _, g := range byHome {
		if len(g) >= 3 {
			keys = g[:3]
			break
		}
	}
	if len(keys) != 3 {
		t.Fatal("no colliding keys")
	}
	for _, k := range keys {
		tbl.put(k, int32(k))
	}
	tbl.del(keys[1])
	for _, k := range []uint32{keys[0], keys[2]} {
		if v, ok := tbl.get(k); !ok || v != int32(k) {
			t.Fatalf("key %d lost after deleting a colliding key: %d %v", k, v, ok)
		}
	}
	if _, ok := tbl.get(keys[1]); ok {
		t.Fatal("deleted key still found")
	}
	// The freed entry is reusable and still reachable.
	reuse := keys[2] + 32 // same home bucket as keys[2]
	tbl.put(reuse, int32(reuse))
	if v, ok := tbl.get(reuse); !ok || v != int32(reuse) {
		t.Fatalf("reused key %d not found: %d %v", reuse, v, ok)
	}
}

func TestVisibilityHysteresis(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	h.e.vis[sa] = h.e.vis[sa][:0]
	h.e.vis[sb] = h.e.vis[sb][:0]
	h.e.x[sa], h.e.y[sa] = 1000, 1000
	idB := h.e.id[sb]

	h.e.x[sb], h.e.y[sb] = 1150.5, 1000 // 150.5 units: in the keep band, outside entry
	for i := 0; i < farEvery; i++ {
		fs := framesFor(h.step(), a.session)
		if stateHas(fs, idB) || countOp(fs, protocol.OpInfo) != 0 || visHas(h.e.vis[sa], idB) {
			t.Fatal("entered view at 150.5 units (entry radius is 150)")
		}
	}

	h.e.x[sb] = 1150 // exactly 150 units: enters on the viewer's cycle tick
	fs, _, ok := stepUntilInfo(h, a.session, idB)
	if !ok {
		t.Fatal("did not enter view at 150 units within the cycle")
	}
	if !visHas(h.e.vis[sa], idB) || !infoBeforeState(fs, idB) {
		t.Fatalf("entry at 150 units without INFO before STATE: %v", opsOf(fs))
	}

	h.e.x[sb] = 1150.5 // inside the 151 keep radius, stays over a full cycle
	for i := 0; i < farEvery; i++ {
		tick := h.e.tick
		fs := framesFor(h.step(), a.session)
		if !visHas(h.e.vis[sa], idB) {
			t.Fatal("dropped at 150.5 units after being visible (no hysteresis)")
		}
		if stateHas(fs, idB) != ((tick+h.e.id[sa])%farEvery == 0) {
			t.Fatalf("tick %d: far STATE rhythm off inside hysteresis", tick)
		}
	}

	h.e.x[sb] = 1152 // 152 units: beyond the 151 keep radius, LEAVE within the cycle
	if _, _, ok := stepUntilLeave(h, a.session, idB); !ok {
		t.Fatalf("no LEAVE beyond 151 units within %d ticks", farEvery)
	}
	if visHas(h.e.vis[sa], idB) {
		t.Fatal("vis still holds a player beyond 151")
	}

	h.e.x[sb] = 1148 // re-entry sends INFO again, before STATE
	fs, _, ok = stepUntilInfo(h, a.session, idB)
	if !ok {
		t.Fatal("no INFO on re-entry within the cycle")
	}
	if !infoBeforeState(fs, idB) {
		t.Fatalf("re-entry INFO not before STATE: %v", opsOf(fs))
	}
}

func TestLayerRejectEdgeCases(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.join(c)
	s := h.slot(c)

	c.send(protocol.AppendLayer(nil, 1, 4))
	wantReject(t, framesFor(h.step(), c.session), protocol.OpLayer, rejectLayer)

	// A locked layer on a cell that does not allow it: the map is checked
	// first, so the reason is 16, not 17.
	c0, r0, ok := findCell(h.m, func(mask uint8) bool { return mask == 1 })
	if !ok {
		t.Fatal("no layer-0-only cell")
	}
	x, y := centre(c0, r0)
	h.e.x[s], h.e.y[s] = x, y
	c.send(protocol.AppendLayer(nil, 2, 2))
	wantReject(t, framesFor(h.step(), c.session), protocol.OpLayer, rejectLayer)
	if h.e.layer[s] != 0 {
		t.Fatal("rejected LAYER changed the layer")
	}
}

func TestUseTickZeroAndTwiceInOneTick(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	// HELLO and two USEs in the same tick: tick 0, then the cooldown rejects.
	c.send(protocol.AppendHelloFrame(nil, "panda"), protocol.AppendUse(nil, 1), protocol.AppendUse(nil, 2))
	fs := framesFor(h.step(), c.session)
	if h.e.tick != 1 {
		t.Fatalf("tick = %d, want the USE was handled on tick 0", h.e.tick)
	}
	res, ok := findOp(fs, protocol.OpResult)
	if !ok {
		t.Fatalf("no RESULT for the first USE on tick 0: %v", opsOf(fs))
	}
	if seq := binary.LittleEndian.Uint32(res.payload); seq != 1 {
		t.Fatalf("RESULT seq = %d, want 1", seq)
	}
	if n := countOp(fs, protocol.OpResult); n != 1 {
		t.Fatalf("%d RESULTs, want 1", n)
	}
	wantReject(t, fs, protocol.OpUse, rejectTooSoon)
}

func TestWorldEdgeVisibility(t *testing.T) {
	h := newHarness(t)
	a := h.addClient()
	b := h.addClient()
	h.join(a)
	h.join(b)
	sa, sb := h.slot(a), h.slot(b)
	for _, tc := range []struct{ ax, ay, bx, by float32 }{
		{0, 0, 10, 10},
		{10000, 10000, 9990, 9990},
	} {
		h.e.vis[sa] = h.e.vis[sa][:0]
		h.e.vis[sb] = h.e.vis[sb][:0]
		h.e.x[sa], h.e.y[sa] = tc.ax, tc.ay
		h.e.x[sb], h.e.y[sb] = tc.bx, tc.by
		fs := framesFor(h.step(), a.session)
		if !stateHas(fs, h.e.id[sb]) {
			t.Fatalf("no STATE at world corner (%v, %v)", tc.ax, tc.ay)
		}
	}
}

func TestUnjoinedSessionTimeout(t *testing.T) {
	h := newHarness(t)
	c := h.addClient()
	h.step() // CONNECT is processed: a slot exists, no HELLO yet
	if _, ok := h.e.slotOf.get(c.session); !ok {
		t.Fatal("connected session has no slot")
	}
	for i := 0; i < 5*h.e.cfg.TickRate; i++ {
		h.step()
	}
	if _, ok := h.e.slotOf.get(c.session); ok {
		t.Fatal("session without HELLO survived past 5 s")
	}
}

func TestCloseIdempotent(t *testing.T) {
	h := newHarnessWorkers(t, 4)
	c := h.addClient()
	h.join(c)
	h.e.Close()
	h.e.Close()
}

type fanoutCoverageTransport struct {
	*transport.InMemoryAdapter
	t       *testing.T
	workers int
	mu      sync.Mutex
	last    map[uint32]uint32 // session -> tick it last got a snapshot for
	per     map[uint32]int    // tick -> snapshots sent
}

func (tx *fanoutCoverageTransport) SendTickState(worker int, session, tick uint32, rel []byte, state transport.StateView) {
	socket := int(session & 15)
	if want := socket % tx.workers; worker != want {
		tx.t.Errorf("tick %d: socket %d sent by worker %d, want %d", tick, socket, worker, want)
	}
	tx.mu.Lock()
	if lt, ok := tx.last[session]; ok && lt == tick {
		tx.t.Errorf("session %d got two snapshots on tick %d", session, tick)
	}
	tx.last[session] = tick
	tx.per[tick]++
	tx.mu.Unlock()
	tx.InMemoryAdapter.SendTickState(worker, session, tick, rel, state)
}

// TestFanoutSocketOwnership checks that each active player gets a single
// snapshot per tick from the worker assigned to its socket, including worker
// counts that leave several sockets per worker.
func TestFanoutSocketOwnership(t *testing.T) {
	for _, workers := range []int{1, 3, 4, 8} {
		t.Run(strconv.Itoa(workers), func(t *testing.T) { testFanoutSocketOwnership(t, workers) })
	}
}

func testFanoutSocketOwnership(t *testing.T, workers int) {
	h := newHarnessWorkers(t, workers)
	defer h.e.Close()
	tx := &fanoutCoverageTransport{
		InMemoryAdapter: h.a, t: t, workers: workers,
		last: make(map[uint32]uint32), per: make(map[uint32]int),
	}
	h.e.tx = tx
	for range transport.MaxPorts * 2 {
		h.addClient().send(protocol.AppendHelloFrame(nil, "panda"))
	}
	h.step()
	if len(h.e.active) != transport.MaxPorts*2 {
		t.Fatalf("joined %d players, want %d", len(h.e.active), transport.MaxPorts*2)
	}
	// Stack viewers together so every worker exercises near- and far-ring scans.
	for _, s := range h.e.active {
		h.e.x[s], h.e.y[s] = 2000+float32(s%16)*5, 2000+float32(s/16)*5
	}
	for i := 0; i < 4; i++ {
		tick := h.e.tick
		h.step()
		tx.mu.Lock()
		if got, want := tx.per[tick], len(h.e.active); got != want {
			tx.mu.Unlock()
			t.Fatalf("tick %d: %d snapshots, want %d", tick, got, want)
		}
		for _, c := range h.clients {
			if _, ok := h.e.slotOf.get(c.session); ok && tx.last[c.session] != tick {
				tx.mu.Unlock()
				t.Fatalf("tick %d: session %d got no snapshot", tick, c.session)
			}
		}
		tx.mu.Unlock()
	}
}

// quietTransport swallows fused STATE sends so the differential test can call
// fanPlayer directly without touching the session layer.
type quietTransport struct{ *transport.InMemoryAdapter }

func (quietTransport) SendTickState(int, uint32, uint32, []byte, transport.StateView) {}

// referenceFanPlayer is the pre-split row walk kept as the differential oracle:
// one loop over [a, b) with a per-entry distance test and interior check.
func referenceFanPlayer(e *Engine, w *fanWorker, v int32) {
	vx, vy := e.x[v], e.y[v]
	tick := e.tick
	prev := e.vis[v]
	w.idx = w.idx[:0]
	w.next = w.next[:0]
	w.leaves = w.leaves[:0]

	w.gen += 2
	if w.gen >= 1<<32 {
		clear(w.stamp)
		w.gen = 2
	}
	was, kept := w.gen<<32, (w.gen+1)<<32
	for _, p := range prev {
		w.stamp[uint32(p)] = was | uint64(uint32(p>>32))
	}

	full := (tick+e.id[v])%farEvery == 0
	scan, scan2 := float32(nearRadius), float32(nearRadius2)
	fastR2 := float32(nearRadius2)
	if full {
		scan, scan2 = float32(aoiKeep), float32(aoiKeep2)
		fastR2 = float32(aoiRadius2)
	}

	keptN := 0
	g := &e.grid
	rowLo := cellAxis(vy - scan - 0.01)
	rowHi := cellAxis(vy + scan + 0.01)
	half := float32(terrain.CellSize) / 2
	for gy := rowLo; gy <= rowHi; gy++ {
		top := float32(gy) * terrain.CellSize
		bot := top + terrain.CellSize
		var ddy float32
		if vy < top {
			ddy = top - vy
		} else if vy > bot {
			ddy = vy - bot
		}
		if ddy > scan {
			continue
		}
		wdt := float32(math.Sqrt(float64(scan2-ddy*ddy))) + 0.01
		x0 := cellAxis(vx - wdt)
		x1 := cellAxis(vx + wdt)
		row := gy * terrain.Grid
		a := g.start[row+x0]
		b := g.start[row+x1+1]
		if a == b {
			continue
		}
		var ia, ib uint32
		fy := vy - (top + half)
		if fy < 0 {
			fy = -fy
		}
		fy += half
		if fy*fy <= fastR2 {
			if m := float32(math.Sqrt(float64(fastR2-fy*fy))) - 0.05; m >= 0 {
				lo := max(int(math.Ceil(float64((vx-m)/terrain.CellSize))), x0)
				hi := min(int(math.Floor(float64((vx+m)/terrain.CellSize)))-1, x1)
				if lo <= hi {
					ia = g.start[row+lo]
					ib = g.start[row+hi+1]
				}
			}
		}
		slots := g.slot[a:b]
		pxs := g.px[a:b]
		pys := g.py[a:b]
		gids := g.gid[a:b]
		for k := range slots {
			s := int32(slots[k])
			if s == v {
				continue
			}
			pos := a + uint32(k)
			var d2 float32
			if pos < ia || pos >= ib {
				ddx := pxs[k] - vx
				dey := pys[k] - vy
				d2 = ddx*ddx + dey*dey
				if d2 > scan2 {
					continue
				}
			}
			id := gids[k]
			if w.stamp[s] != was|uint64(id) {
				if d2 > aoiRadius2 {
					continue
				}
				e.rel[v] = protocol.AppendInfo(e.rel[v], id, e.names[s])
				w.idx = append(w.idx, pos)
				w.stamp[s] = kept | uint64(id)
				w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
				continue
			}
			if full {
				w.stamp[s] = kept | uint64(id)
				w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
				w.idx = append(w.idx, pos)
				keptN++
			} else {
				w.idx = append(w.idx, pos)
			}
		}
	}

	if !full {
		e.vis[v] = append(e.vis[v], w.next...)
	} else {
		if keptN != len(prev) {
			for _, p := range prev {
				if w.stamp[uint32(p)] != kept|uint64(uint32(p>>32)) {
					w.leaves = append(w.leaves, uint32(p>>32))
				}
			}
		}
		for off := 0; off < len(w.leaves); off += leaveChunk {
			end := min(off+leaveChunk, len(w.leaves))
			e.rel[v] = protocol.AppendLeave(e.rel[v], tick, w.leaves[off:end])
		}
		e.vis[v] = append(e.vis[v][:0], w.next...)
	}
}

// TestFanPlayerSplitScanMatchesReference drives the split row scan and the old
// unsplit one over the same dense crowd and boundary points, on both the full
// cycle and off-cycle ticks, and requires identical INFO, STATE and LEAVE.
func TestFanPlayerSplitScanMatchesReference(t *testing.T) {
	h := newHarnessN(t, 1, 96)
	defer h.e.Close()
	e := h.e
	e.tx = quietTransport{h.a}
	const n = 48
	for i := 0; i < n; i++ {
		h.join(h.addClient())
	}
	if len(e.active) != n {
		t.Fatalf("joined %d players, want %d", len(e.active), n)
	}

	// Boundary distances (50, 150, 151), cell edges at multiples of 25, and a
	// dense 8x5 crowd so every row has interior and fringe entries.
	offsets := [][2]float32{
		{50, 0}, {0, 50}, {150, 0}, {0, 150}, {150.5, 0}, {0, 150.5},
		{151, 0}, {0, 151}, {151.5, 0}, {0, 151.5}, {149.9, 0}, {0, 149.9},
		{25, 0}, {0, 25}, {12.5, 12.5}, {-25, 0}, {0, -25}, {-50, 0},
		{150, 150}, {-150, -150}, {100, 100}, {151, 151}, {149, 149},
	}
	for i := 0; i < n; i++ {
		s := e.active[i]
		if i == 0 {
			e.x[s], e.y[s] = 2000, 2000 // exactly on a cell boundary
			continue
		}
		if i <= len(offsets) {
			o := offsets[i-1]
			e.x[s], e.y[s] = 2000+o[0], 2000+o[1]
			continue
		}
		k := i - len(offsets) - 1
		e.x[s] = 2000 - 40 + float32(k%8)*10
		e.y[s] = 2000 - 25 + float32(k/8)*10
	}
	e.grid.build(e)

	// Every viewer starts from a mix of seen and unseen players so the run hits
	// INFO (unseen entry), retained far-ring entries and LEAVE.
	bases := make(map[int32][]uint64, n)
	for _, v := range e.active {
		base := make([]uint64, 0, n)
		for i, s := range e.active {
			if s == v || i%3 == 0 {
				continue
			}
			base = append(base, uint64(e.id[s])<<32|uint64(uint32(s)))
		}
		bases[v] = base
	}

	newW := &fanWorker{
		id: 0, stamp: make([]uint64, e.cfg.MaxPlayers),
		idx: make([]uint32, 0, n), next: make([]uint64, 0, n),
		leaves: make([]uint32, 0, n),
	}
	refW := &fanWorker{
		id: 0, stamp: make([]uint64, e.cfg.MaxPlayers),
		idx: make([]uint32, 0, n), next: make([]uint64, 0, n),
		leaves: make([]uint32, 0, n),
	}
	run := func(w *fanWorker, v int32, reference bool) (rel []byte, vis []uint64, idx []uint32) {
		base := bases[v]
		e.vis[v] = append(e.vis[v][:0], base...)
		e.rel[v] = e.rel[v][:0]
		w.gen, w.idx, w.next, w.leaves = 0, w.idx[:0], w.next[:0], w.leaves[:0]
		clear(w.stamp)
		if reference {
			referenceFanPlayer(e, w, v)
		} else {
			e.fanPlayer(w, v)
		}
		return append([]byte(nil), e.rel[v]...), append([]uint64(nil), e.vis[v]...), append([]uint32(nil), w.idx...)
	}

	viewers := []int32{e.active[0], e.active[1], e.active[2], e.active[len(e.active)-1]}
	for _, tick := range []uint32{0, 1, 2, 3} {
		e.tick = tick
		for _, v := range viewers {
			relNew, visNew, idxNew := run(newW, v, false)
			relRef, visRef, idxRef := run(refW, v, true)
			if !bytes.Equal(relNew, relRef) {
				t.Fatalf("tick %d slot %d: rel frames differ\nnew %x\nref %x", tick, v, relNew, relRef)
			}
			if !slices.Equal(visNew, visRef) {
				t.Fatalf("tick %d slot %d: visible set differs\nnew %v\nref %v", tick, v, visNew, visRef)
			}
			if !slices.Equal(idxNew, idxRef) {
				t.Fatalf("tick %d slot %d: STATE indexes differ\nnew %v\nref %v", tick, v, idxNew, idxRef)
			}
		}
	}
}

type bindTransport struct {
	*transport.InMemoryAdapter
	mu    sync.Mutex
	binds map[int]int
}

func (tx *bindTransport) BindWorkerThread(worker int) {
	tx.mu.Lock()
	tx.binds[worker]++
	tx.mu.Unlock()
}

// TestFanLoopBindsWorkerThreads checks every fan goroutine binds its own OS
// thread exactly once, even across many ticks.
func TestFanLoopBindsWorkerThreads(t *testing.T) {
	const workers = 4
	h := newHarnessWorkers(t, workers)
	defer h.e.Close()
	tx := &bindTransport{InMemoryAdapter: h.a, binds: make(map[int]int)}
	h.e.tx = tx
	c := h.addClient()
	h.join(c)
	for i := 0; i < 3; i++ {
		h.step()
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	for w := 0; w < workers; w++ {
		if got := tx.binds[w]; got != 1 {
			t.Fatalf("worker %d bound %d times, want 1", w, got)
		}
	}
}

// ---------------------------------------------------------------- benchmark

// BenchmarkEngineTick measures a steady-state tick with all 1,024 players
// connected and acking: simulation, the counting-sort grid and the parallel AOI
// fan-out over an InMemoryAdapter. It must report 0 B/op and 0 allocs/op.
func BenchmarkEngineTick(b *testing.B) {
	const players = 1024
	workers := 4
	m := terrain.Generate(7)
	a := transport.NewInMemoryAdapter(workers)
	e := New(Config{MaxPlayers: players, Workers: workers, HotspotSeed: 42}, m, a, nil)
	defer e.Close()
	now := time.Unix(1_000_000, 0)
	// The fake clock must start before the sessions do, or the first tick
	// times every one of them out.
	a.Tick(now)

	clients := make([]*testClient, players)
	byID := make(map[uint32]*testClient, players)
	for i := range clients {
		c := newTestClient(b, a, i%transport.MaxPorts, uint16(10000+i), uint64(i+1))
		c.hello()
		c.connect()
		c.send(protocol.AppendHelloFrame(nil, "bot"))
		clients[i] = c
	}
	e.StepTick(now)
	now = now.Add(50 * time.Millisecond)
	for _, c := range clients {
		byID[c.session] = c
	}

	// Spread the crowd over a busy square, then drain the join traffic.
	for i, s := range e.active {
		e.x[s] = 4000 + float32(i%40)*40
		e.y[s] = 4000 + float32(i/40)*40
	}

	var sent []transport.SentDatagram
	// ackTick acks every reliable sequence the server actually sent, reusing
	// the datagram buffers so the measured loop stays allocation-free.
	ackTick := func() {
		sent = a.TakeSent(sent[:0])
		for i := range sent {
			dg := sent[i].Data
			if len(dg) < protocol.DataHdr || dg[0] != protocol.KindData {
				continue
			}
			c := byID[binary.LittleEndian.Uint32(dg[1:])]
			if c != nil {
				if rn := binary.LittleEndian.Uint32(dg[13:]); rn > c.recvNext {
					c.recvNext = rn
				}
			}
		}
		for _, c := range clients {
			d, at := protocol.AppendDataHeader(c.ack[:0], c.session, c.recvNext, 0, c.nextSeq, 0, 1)
			protocol.SetNRel(d, at, 0)
			c.ack = d
			c.inject(d)
		}
	}
	for i := 0; i < 40; i++ {
		e.StepTick(now)
		now = now.Add(50 * time.Millisecond)
		ackTick()
	}
	if got := len(e.active); got != players {
		b.Fatalf("after warmup %d players are active, want %d", got, players)
	}
	if len(sent) < players {
		b.Fatalf("after warmup %d snapshots were emitted, want at least %d", len(sent), players)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.StepTick(now)
		now = now.Add(50 * time.Millisecond)
		ackTick()
	}
	b.StopTimer()
	if got := len(e.active); got != players {
		b.Fatalf("at the end %d players are active, want %d", got, players)
	}
	if len(sent) < players {
		b.Fatalf("at the end %d snapshots were emitted, want at least %d", len(sent), players)
	}
}
