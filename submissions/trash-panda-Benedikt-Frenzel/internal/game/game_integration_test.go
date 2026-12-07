package game

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trash-panda/internal/engine"
	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

// coreUseRewards mirrors data/core.json for the Core Balance cross-checks.
var coreUseRewards = [6]uint64{1, 5, 25, 100, 1000, 10000}

// blockMap is a tiny world: a 3x3 spawn block of manhole cells (layers 0+2)
// inside district 6 and Layer 2 everywhere else. Every spawn lands in the
// block, the block allows LAYER 2, and a Hideout is placed in it, so a single
// test can cover layers, shopping and local broadcasts without walking.
func blockMap(t *testing.T) *terrain.Map {
	t.Helper()
	var b strings.Builder
	b.WriteString("free 3\nhotspot 1\n")
	for r := 0; r < terrain.Grid; r++ {
		for c := 0; c < terrain.Grid; c++ {
			if c >= 200 && c < 203 && r >= 100 && r < 103 {
				b.WriteByte('5')
			} else {
				b.WriteByte('4')
			}
		}
		b.WriteByte('\n')
	}
	path := filepath.Join(t.TempDir(), "terrain.txt")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := terrain.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// ---------------------------------------------------------------- wire harness

// wireClient drives the real transport handshake against an InMemoryAdapter,
// exactly like tide-bot's ClientConn.
type wireClient struct {
	t        *testing.T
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

func newWireClient(t *testing.T, a *transport.InMemoryAdapter, sock int, port uint16, nonce uint64) *wireClient {
	return &wireClient{
		t:        t,
		a:        a,
		sock:     sock,
		addr:     transport.Addr{IP: [4]byte{127, 0, 0, 1}, Port: port},
		nonce:    nonce,
		nextSeq:  1,
		recvNext: 1,
	}
}

func (c *wireClient) inject(d []byte) { c.a.Inject(c.sock, c.addr, d) }

func (c *wireClient) hello() {
	c.inject(protocol.AppendHello(nil, c.nonce))
	sent := c.a.TakeSent(nil)
	if len(sent) != 1 {
		c.t.Fatalf("HELLO got %d replies, want 1", len(sent))
	}
	n, cookie, err := protocol.DecodeChallenge(sent[0].Data)
	if err != nil || n != c.nonce {
		c.t.Fatalf("CHALLENGE nonce %#x, %v; want %#x", n, err, c.nonce)
	}
	c.cookie = cookie
}

func (c *wireClient) connect() {
	c.inject(protocol.AppendConnect(nil, c.nonce, c.cookie))
	sent := c.a.TakeSent(nil)
	if len(sent) != 1 {
		c.t.Fatalf("CONNECT got %d replies, want 1", len(sent))
	}
	n, sid, err := protocol.DecodeAccept(sent[0].Data)
	if err != nil || n != c.nonce || sid == 0 {
		c.t.Fatalf("ACCEPT nonce %#x session %d, %v", n, sid, err)
	}
	c.session = sid
}

// send queues whole frames as one reliable message.
func (c *wireClient) send(frames ...[]byte) {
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

// keepalive acks everything the server sent and sends an empty DATA.
func (c *wireClient) keepalive(sent []transport.SentDatagram) {
	next := c.recvNext
	for _, dg := range sent {
		if len(dg.Data) < protocol.DataHdr || dg.Data[0] != protocol.KindData {
			continue
		}
		data, err := protocol.DecodeData(dg.Data, nil)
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

// ackDatagram acks every reliable message forever; the alloc test injects it
// each tick so the reliable backlog never piles up.
func (c *wireClient) ackDatagram() []byte {
	d, at := protocol.AppendDataHeader(nil, c.session, ^uint32(0), 0, c.nextSeq, 0, 1)
	protocol.SetNRel(d, at, 0)
	return d
}

type wireHarness struct {
	t       *testing.T
	e       *engine.Engine
	a       *transport.InMemoryAdapter
	m       *terrain.Map
	now     time.Time
	clients []*wireClient
	sent    []transport.SentDatagram
}

func newWireHarness(t *testing.T) *wireHarness {
	t.Helper()
	m := blockMap(t)
	a := transport.NewInMemoryAdapter(1)
	e := engine.New(engine.Config{MaxPlayers: 8, Workers: 1, HotspotSeed: 42}, m, a, New(m, 8))
	h := &wireHarness{t: t, e: e, a: a, m: m, now: time.Unix(1_000_000, 0)}
	a.Tick(h.now)
	return h
}

func (h *wireHarness) addClient() *wireClient {
	i := len(h.clients)
	c := newWireClient(h.t, h.a, i%transport.MaxPorts, uint16(41000+i), uint64(i+1))
	c.hello()
	c.connect()
	h.clients = append(h.clients, c)
	return c
}

// step advances one tick and returns every frame sent, tagged by session.
func (h *wireHarness) step() []gotFrame {
	h.e.StepTick(h.now)
	h.now = h.now.Add(50 * time.Millisecond)
	h.sent = h.a.TakeSent(h.sent[:0])
	frames := decodeSent(h.t, h.sent)
	for _, c := range h.clients {
		c.keepalive(h.sent)
	}
	return frames
}

func (h *wireHarness) join(c *wireClient) []gotFrame {
	c.send(protocol.AppendHelloFrame(nil, "panda"))
	return h.step()
}

type gotFrame struct {
	session uint32
	op      uint8
	payload []byte
}

func decodeSent(t *testing.T, sent []transport.SentDatagram) []gotFrame {
	t.Helper()
	var out []gotFrame
	for _, dg := range sent {
		if len(dg.Data) < protocol.DataHdr || dg.Data[0] != protocol.KindData {
			continue
		}
		data, err := protocol.DecodeData(dg.Data, nil)
		if err != nil {
			t.Fatalf("DecodeData: %v", err)
		}
		add := func(buf []byte) {
			for p := 0; p < len(buf); {
				f, n, err := protocol.DecodeFrame(buf[p:])
				if err != nil {
					t.Fatalf("DecodeFrame: %v", err)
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

func framesFor(fs []gotFrame, session uint32) []gotFrame {
	var out []gotFrame
	for _, f := range fs {
		if f.session == session {
			out = append(out, f)
		}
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
	t.Fatalf("no REJECT(%#x, %d) in %d frames", op, reason, len(fs))
}

// ---------------------------------------------------------------- the test

func TestIntegrationGameRules(t *testing.T) {
	h := newWireHarness(t)
	defer h.e.Close()
	alice := h.addClient()
	bob := h.addClient()

	if _, ok := findOp(framesFor(h.join(alice), alice.session), protocol.ExtProfile); !ok {
		t.Fatal("no PROFILE on join")
	}
	h.join(bob)

	// Layer 2 is locked before the pass: REJECT(LAYER, 17).
	alice.send(protocol.AppendLayer(nil, 1, 2))
	wantReject(t, framesFor(h.step(), alice.session), protocol.OpLayer, 17)

	// Scavenge until the Sewer Pass is affordable, tracking Caps from PROFILE
	// and Core Balance from RESULT.
	var caps, balance uint64
	seq := uint32(2)
	for uses := 0; uses < 1000 && caps < layerCost[2]; uses++ {
		alice.send(protocol.AppendUse(nil, seq))
		seq++
		for _, f := range framesFor(h.step(), alice.session) {
			switch f.op {
			case protocol.ExtProfile:
				caps = binary.LittleEndian.Uint64(f.payload)
			case protocol.OpResult:
				balance = binary.LittleEndian.Uint64(f.payload[6:])
			}
		}
		for k := 0; k < 19; k++ {
			h.step()
		}
	}
	if caps < layerCost[2] {
		t.Fatalf("only %d Caps after 1000 scavenges", caps)
	}

	// Spending Caps at the Hideout unlocks the layer and lowers only Caps.
	alice.send(protocol.AppendShopBuy(nil, 0, 2))
	fs := framesFor(h.step(), alice.session)
	prof, ok := findOp(fs, protocol.ExtProfile)
	if !ok {
		t.Fatalf("no PROFILE after SHOP_BUY (%d frames)", len(fs))
	}
	if got := binary.LittleEndian.Uint64(prof.payload); got != caps-layerCost[2] {
		t.Fatalf("Caps after the pass = %d, want %d", got, caps-layerCost[2])
	}
	if prof.payload[8]&4 == 0 {
		t.Fatal("PROFILE does not show the Sewer unlock")
	}

	// Core Balance is untouched by Caps spending: the next USE still adds.
	alice.send(protocol.AppendUse(nil, seq))
	seq++
	fs = framesFor(h.step(), alice.session)
	res, ok := findOp(fs, protocol.OpResult)
	if !ok {
		t.Fatal("no RESULT after USE")
	}
	outcome := binary.LittleEndian.Uint16(res.payload[4:])
	if got, want := binary.LittleEndian.Uint64(res.payload[6:]), balance+coreUseRewards[outcome]; got != want {
		t.Fatalf("Core Balance = %d, want %d: spending Caps must not touch it", got, want)
	}

	// The unlocked layer now switches, and TICK_END carries it.
	alice.send(protocol.AppendLayer(nil, seq, 2))
	seq++
	fs = framesFor(h.step(), alice.session)
	if n := countOp(fs, protocol.OpReject); n != 0 {
		t.Fatalf("LAYER 2 rejected after the pass: %d rejects", n)
	}
	te, ok := findOp(fs, protocol.OpTickEnd)
	if !ok || te.payload[17] != 2 {
		t.Fatalf("TICK_END layer = %d, want 2", te.payload[17])
	}

	// A nearby player hears a chat, delivered through the spatial broadcast.
	alice.send(protocol.AppendChat(nil, "hi"))
	fs = h.step()
	if _, ok := findOp(framesFor(fs, bob.session), protocol.ExtChatEvt); !ok {
		t.Fatal("nearby player did not get the chat")
	}
	if _, ok := findOp(framesFor(fs, alice.session), protocol.ExtChatEvt); !ok {
		t.Fatal("speaker did not get their own chat back")
	}

	// Steady state with live players, including a heatmap tick: 0 allocs.
	for h.e.Tick() < 130 {
		h.step()
	}
	for _, c := range h.clients {
		c.ack = c.ackDatagram()
	}
	n := testing.AllocsPerRun(100, func() {
		h.e.StepTick(h.now)
		h.now = h.now.Add(50 * time.Millisecond)
		h.sent = h.a.TakeSent(h.sent[:0])
		for _, c := range h.clients {
			h.a.Inject(c.sock, c.addr, c.ack)
		}
	})
	if n != 0 {
		t.Fatalf("StepTick with live players allocates %v/op, want 0", n)
	}
}
