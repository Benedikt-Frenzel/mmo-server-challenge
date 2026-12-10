package game

import (
	"bytes"
	"encoding/binary"
	"testing"

	"trash-panda/internal/engine"
	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
)

// ---------------------------------------------------------------- fakes

// outFrame is one frame the game handed to the host, tagged by recipient.
type outFrame struct {
	slot  int
	frame []byte
}

// fakeHost records extension output. Broadcast mirrors the engine's contract
// (every joined player within radius gets the frame) over a fixed player set.
type fakeHost struct {
	players []engine.PlayerExt
	sent    []outFrame
	all     [][]byte
}

func (h *fakeHost) Send(slot int, frame []byte) {
	h.sent = append(h.sent, outFrame{slot, append([]byte(nil), frame...)})
}

func (h *fakeHost) Broadcast(x, y, radius float32, frame []byte) {
	for _, p := range h.players {
		dx, dy := p.X-x, p.Y-y
		if dx*dx+dy*dy <= radius*radius {
			h.sent = append(h.sent, outFrame{p.Slot, append([]byte(nil), frame...)})
		}
	}
}

func (h *fakeHost) BroadcastAll(frame []byte) {
	h.all = append(h.all, append([]byte(nil), frame...))
}

// to returns every frame sent to slot, in order.
func (h *fakeHost) to(slot int) [][]byte {
	var out [][]byte
	for _, f := range h.sent {
		if f.slot == slot {
			out = append(out, f.frame)
		}
	}
	return out
}

// nullHost is an allocation-free host for the zero-alloc check.
type nullHost struct{}

func (nullHost) Send(int, []byte)                            {}
func (nullHost) Broadcast(float32, float32, float32, []byte) {}
func (nullHost) BroadcastAll([]byte)                         {}

// ---------------------------------------------------------------- helpers

func newGame(t *testing.T) (*Game, *terrain.Map, *fakeHost) {
	t.Helper()
	m := terrain.Generate(1)
	return New(m, 8), m, &fakeHost{}
}

func ctxAt(h engine.ExtHost, tick uint32) engine.TickContext {
	return engine.TickContext{Tick: tick, Host: h}
}

func decode(t *testing.T, b []byte) protocol.Frame {
	t.Helper()
	f, n, err := protocol.DecodeFrame(b)
	if err != nil || n != len(b) {
		t.Fatalf("decode %x: %v (used %d of %d)", b, err, n, len(b))
	}
	return f
}

func profile(t *testing.T, b []byte) (caps uint64, mask, owned, hat uint8) {
	t.Helper()
	f := decode(t, b)
	if f.Opcode != protocol.ExtProfile {
		t.Fatalf("opcode %#x, want PROFILE %#x", f.Opcode, protocol.ExtProfile)
	}
	p := f.Payload
	return binary.LittleEndian.Uint64(p), p[8], p[9], p[10]
}

func dumpRes(t *testing.T, b []byte) (kind, id uint8, v uint32, hat uint8) {
	t.Helper()
	f := decode(t, b)
	if f.Opcode != protocol.ExtDumpsterRes {
		t.Fatalf("opcode %#x, want DUMPSTER_RES %#x", f.Opcode, protocol.ExtDumpsterRes)
	}
	p := f.Payload
	return p[0], p[1], binary.LittleEndian.Uint32(p[2:]), p[6]
}

// farFromHideouts returns a point at least 200 units from every hideout.
func farFromHideouts(m *terrain.Map) (float32, float32) {
	for y := float32(12.5); y < 10000; y += 250 {
		for x := float32(12.5); x < 10000; x += 250 {
			ok := true
			for _, h := range m.Hideouts {
				if within(x, y, h.X, h.Y, 200) {
					ok = false
					break
				}
			}
			if ok {
				return x, y
			}
		}
	}
	return 0, 0
}

// ---------------------------------------------------------------- join & caps

func TestJoinProfileAndCapsIsolation(t *testing.T) {
	g, m, h := newGame(t)
	p := engine.PlayerExt{Slot: 0, ID: 7, Balance: 1234}
	g.OnPlayerJoin(ctxAt(h, 0), &p)

	if p.Caps != 0 || p.Hat != 0 || p.Emote != 0 {
		t.Fatalf("join state = caps %d hat %d emote %d, want zeros", p.Caps, p.Hat, p.Emote)
	}
	if p.UnlockedLayerMask != m.Free {
		t.Fatalf("unlocked = %X, want the free layers %X", p.UnlockedLayerMask, m.Free)
	}
	caps, mask, owned, hat := profile(t, h.to(0)[0])
	if caps != 0 || mask != m.Free || owned != 0 || hat != 0 {
		t.Fatalf("join PROFILE = %d %X %X %d", caps, mask, owned, hat)
	}

	// A common find credits Caps 1:1 and never touches Core Balance.
	g.OnUseReward(ctxAt(h, 1), &p, 0, 7)
	if p.Caps != 7 || p.Balance != 1234 {
		t.Fatalf("after USE: caps %d balance %d, want 7 and 1234", p.Caps, p.Balance)
	}
	if caps, _, _, _ = profile(t, h.to(0)[1]); caps != 7 {
		t.Fatalf("PROFILE caps = %d, want 7", caps)
	}
	if p.Emote != 1 {
		t.Fatalf("common find emote = %d, want Scavenging (1)", p.Emote)
	}

	// An epic find cheers and keeps Core Balance immutable.
	g.OnUseReward(ctxAt(h, 2), &p, 3, 100)
	if p.Caps != 107 || p.Balance != 1234 {
		t.Fatalf("after epic USE: caps %d balance %d, want 107 and 1234", p.Caps, p.Balance)
	}
	if p.Emote != 5 {
		t.Fatalf("epic find emote = %d, want Victory Cheer (5)", p.Emote)
	}
}

// ---------------------------------------------------------------- shop

func TestShopLayerPass(t *testing.T) {
	g, m, h := newGame(t)
	p := engine.PlayerExt{Slot: 0, ID: 1, Balance: 9999}
	p.X, p.Y = m.Hideouts[0].X, m.Hideouts[0].Y
	g.OnPlayerJoin(ctxAt(h, 0), &p)
	p.Caps = 200

	// The mask lacks the Sewer bit, so the engine rejects LAYER with 17.
	if p.UnlockedLayerMask&(1<<2) != 0 {
		t.Fatal("Sewer unlocked at join")
	}
	g.HandleExtension(ctxAt(h, 1), &p, protocol.ExtShopBuy, []byte{0, 2})
	if p.UnlockedLayerMask&(1<<2) == 0 {
		t.Fatal("Sewer Pass did not unlock layer 2")
	}
	if p.Caps != 50 || p.Balance != 9999 {
		t.Fatalf("after Sewer Pass: caps %d balance %d, want 50 and 9999", p.Caps, p.Balance)
	}
	if caps, mask, _, _ := profile(t, h.to(0)[1]); caps != 50 || mask&4 == 0 {
		t.Fatalf("PROFILE after Sewer Pass = %d %X", caps, mask)
	}

	// Rooftop needs 600: 50 Caps is not enough.
	g.HandleExtension(ctxAt(h, 2), &p, protocol.ExtShopBuy, []byte{0, 3})
	if p.UnlockedLayerMask&(1<<3) != 0 || p.Caps != 50 {
		t.Fatalf("Trash Glider bought without Caps: mask %X caps %d", p.UnlockedLayerMask, p.Caps)
	}
	p.Caps = 600
	g.HandleExtension(ctxAt(h, 3), &p, protocol.ExtShopBuy, []byte{0, 3})
	if p.UnlockedLayerMask&(1<<3) == 0 || p.Caps != 0 {
		t.Fatalf("after Trash Glider: mask %X caps %d", p.UnlockedLayerMask, p.Caps)
	}

	// Away from every hideout the shop does nothing.
	x, y := farFromHideouts(m)
	p.X, p.Y, p.Caps = x, y, 1000
	mask := p.UnlockedLayerMask
	g.HandleExtension(ctxAt(h, 4), &p, protocol.ExtShopBuy, []byte{0, 2})
	if p.UnlockedLayerMask != mask || p.Caps != 1000 {
		t.Fatalf("far shop purchase went through: mask %X caps %d", p.UnlockedLayerMask, p.Caps)
	}

	// A malformed item id is ignored.
	p.X, p.Y = m.Hideouts[0].X, m.Hideouts[0].Y
	g.HandleExtension(ctxAt(h, 5), &p, protocol.ExtShopBuy, []byte{0, 9})
	if p.Caps != 1000 {
		t.Fatalf("bad item id changed caps: %d", p.Caps)
	}
}

func TestShopHatsAndFlags(t *testing.T) {
	g, m, h := newGame(t)
	p := engine.PlayerExt{Slot: 0, ID: 1}
	p.X, p.Y = m.Hideouts[1].X, m.Hideouts[1].Y
	g.OnPlayerJoin(ctxAt(h, 0), &p)
	p.Caps = 1000

	g.HandleExtension(ctxAt(h, 1), &p, protocol.ExtShopBuy, []byte{1, 2})
	if p.Hat != 2 || p.Caps != 900 {
		t.Fatalf("buy hat 2: hat %d caps %d, want 2 and 900", p.Hat, p.Caps)
	}
	// The engine packs Hat into flags bits 2-4.
	if _, hat, _ := protocol.UnpackFlags(protocol.PackFlags(0, p.Hat, p.Emote)); hat != 2 {
		t.Fatalf("flags hat = %d, want 2", hat)
	}
	if caps, _, owned, hat := profile(t, h.to(0)[1]); caps != 900 || owned != 1<<2 || hat != 2 {
		t.Fatalf("PROFILE after hat buy = %d owned %X hat %d", caps, owned, hat)
	}

	// Buying the same hat again only re-equips it: no second charge.
	g.HandleExtension(ctxAt(h, 2), &p, protocol.ExtShopBuy, []byte{1, 2})
	if p.Caps != 900 {
		t.Fatalf("re-buy charged: caps %d", p.Caps)
	}

	g.HandleExtension(ctxAt(h, 3), &p, protocol.ExtShopBuy, []byte{2, 0})
	if p.Hat != 0 || p.Caps != 900 {
		t.Fatalf("unequip: hat %d caps %d", p.Hat, p.Caps)
	}

	// Equipping an unowned hat is refused, an owned one works.
	g.HandleExtension(ctxAt(h, 4), &p, protocol.ExtShopBuy, []byte{2, 3})
	if p.Hat != 0 {
		t.Fatalf("equipped unowned hat %d", p.Hat)
	}
	g.HandleExtension(ctxAt(h, 5), &p, protocol.ExtShopBuy, []byte{2, 2})
	if p.Hat != 2 {
		t.Fatalf("equip owned hat: hat %d, want 2", p.Hat)
	}

	// Too poor: nothing changes.
	p.Caps = 10
	g.HandleExtension(ctxAt(h, 6), &p, protocol.ExtShopBuy, []byte{1, 7})
	if p.Hat != 2 || p.Caps != 10 {
		t.Fatalf("bought 1,500-Caps hat with 10: hat %d caps %d", p.Hat, p.Caps)
	}
}

// ---------------------------------------------------------------- dumpster

func TestDumpsterDeterministicSuccess(t *testing.T) {
	g, m, h := newGame(t)
	d := m.Dumpsters[0]
	p := engine.PlayerExt{Slot: 0, ID: 9, Layer: d.Layer, X: d.X, Y: d.Y}
	g.OnPlayerJoin(ctxAt(h, 0), &p)

	g.HandleExtension(ctxAt(h, 0), &p, protocol.ExtDumpsterStart, []byte{0})
	frames := h.to(0)
	if len(frames) != 2 { // PROFILE from join + DUMPSTER_RES
		t.Fatalf("start sent %d frames, want 2", len(frames))
	}
	kind, id, seed, _ := dumpRes(t, frames[1])
	if kind != 0 || id != 0 {
		t.Fatalf("start response = kind %d id %d", kind, id)
	}
	if p.Emote != 2 {
		t.Fatalf("prying emote = %d, want 2", p.Emote)
	}

	targets, wantCaps, hatRoll := pryWheel(seed, d.Layer)
	finish := protocol.AppendDumpsterFinish(nil, 0, targets[:])
	g.HandleExtension(ctxAt(h, 5), &p, protocol.ExtDumpsterFinish, finish[3:])

	frames = h.to(0)
	res := frames[len(frames)-2] // DUMPSTER_RES, then PROFILE
	kind, id, reward, bonus := dumpRes(t, res)
	if kind != 1 || id != 0 || reward != wantCaps {
		t.Fatalf("success response = kind %d id %d reward %d, want kind 1 reward %d", kind, id, reward, wantCaps)
	}
	wantBonus := uint8(0)
	if hatRoll {
		wantBonus = 1 // no hat owned yet, so the first unowned one drops
	}
	if bonus != wantBonus {
		t.Fatalf("bonus hat = %d, want %d", bonus, wantBonus)
	}
	if p.Caps != uint64(wantCaps) {
		t.Fatalf("caps = %d, want %d", p.Caps, wantCaps)
	}
	if p.Emote != 5 {
		t.Fatalf("win emote = %d, want Victory Cheer", p.Emote)
	}
	if caps, _, _, _ := profile(t, frames[len(frames)-1]); caps != p.Caps {
		t.Fatalf("PROFILE caps = %d, want %d", caps, p.Caps)
	}
}

func TestDumpsterFailuresAndCooldown(t *testing.T) {
	g, m, h := newGame(t)
	d := m.Dumpsters[1]
	p := engine.PlayerExt{Slot: 0, ID: 3, Layer: d.Layer, X: d.X, Y: d.Y}
	g.OnPlayerJoin(ctxAt(h, 0), &p)

	// 81 units away: the start is ignored.
	p.X = d.X + dumpsterRadius + 1
	g.HandleExtension(ctxAt(h, 0), &p, protocol.ExtDumpsterStart, []byte{1})
	if len(h.to(0)) != 1 {
		t.Fatal("start accepted beyond 80 units")
	}
	// Wrong layer: ignored.
	p.X, p.Layer = d.X, (d.Layer+1)%4
	g.HandleExtension(ctxAt(h, 1), &p, protocol.ExtDumpsterStart, []byte{1})
	if len(h.to(0)) != 1 {
		t.Fatal("start accepted on the wrong layer")
	}
	// Out-of-range id: ignored.
	p.Layer = d.Layer
	g.HandleExtension(ctxAt(h, 2), &p, protocol.ExtDumpsterStart, []byte{40})
	if len(h.to(0)) != 1 {
		t.Fatal("start accepted dumpster id 40")
	}

	// A real start, then a bad replay: the watchdog fails the attempt.
	g.HandleExtension(ctxAt(h, 3), &p, protocol.ExtDumpsterStart, []byte{1})
	_, _, seed, _ := dumpRes(t, h.to(0)[len(h.to(0))-1])
	targets, _, _ := pryWheel(seed, d.Layer)
	bad := targets
	bad[0] += 50
	finish := protocol.AppendDumpsterFinish(nil, 1, bad[:])
	g.HandleExtension(ctxAt(h, 8), &p, protocol.ExtDumpsterFinish, finish[3:])
	frames := h.to(0)
	if kind, _, _, _ := dumpRes(t, frames[len(frames)-1]); kind != 2 {
		t.Fatalf("bad replay kind = %d, want 2", kind)
	}
	if p.Emote != 0 {
		t.Fatalf("failed attempt left emote %d", p.Emote)
	}

	// The 15 s cooldown starts at the attempt, so an immediate restart is ignored.
	g.HandleExtension(ctxAt(h, 9), &p, protocol.ExtDumpsterStart, []byte{1})
	if len(h.to(0)) != len(frames) {
		t.Fatal("restart accepted inside the 15 s cooldown")
	}
	// Exactly 300 ticks after the first start it is accepted again.
	g.HandleExtension(ctxAt(h, 3+dumpsterCooldown), &p, protocol.ExtDumpsterStart, []byte{1})
	if len(h.to(0)) == len(frames) {
		t.Fatal("restart rejected after the cooldown")
	}

	// An attempt finished too late fails.
	_, _, seed2, _ := dumpRes(t, h.to(0)[len(h.to(0))-1])
	targets2, _, _ := pryWheel(seed2, d.Layer)
	late := protocol.AppendDumpsterFinish(nil, 1, targets2[:])
	g.HandleExtension(ctxAt(h, 3+dumpsterCooldown+dumpsterServerTicks+1), &p, protocol.ExtDumpsterFinish, late[3:])
	frames = h.to(0)
	if kind, _, _, _ := dumpRes(t, frames[len(frames)-1]); kind != 2 {
		t.Fatalf("late finish kind = %d, want 2", kind)
	}
}

func TestPryWheel(t *testing.T) {
	for seed := uint32(0); seed < 2000; seed++ {
		targets, caps, _ := pryWheel(seed, 0)
		if !(targets[0] < targets[1] && targets[1] < targets[2] && targets[2] < dumpsterPressWindow) {
			t.Fatalf("seed %d: targets %v not ordered inside the window", seed, targets)
		}
		if caps < 50 || caps > 150 {
			t.Fatalf("seed %d: street reward %d outside 50..150", seed, caps)
		}
		if _, caps, _ := pryWheel(seed, 2); caps < 150 || caps > 300 {
			t.Fatalf("seed %d: sewer reward %d outside 150..300", seed, caps)
		}
	}

	// The 10% hat roll, over a fixed seed set (deterministic, no flake).
	drops := 0
	for seed := uint32(0); seed < 10000; seed++ {
		if _, _, hat := pryWheel(seed, 0); hat {
			drops++
		}
	}
	if drops < 850 || drops > 1150 {
		t.Fatalf("%d hat drops in 10000, want about 1000", drops)
	}
}

// ---------------------------------------------------------------- social

func socialHost() *fakeHost {
	return &fakeHost{players: []engine.PlayerExt{
		{Slot: 0, ID: 10, X: 1000, Y: 1000},
		{Slot: 1, ID: 11, X: 1149, Y: 1000}, // 149 units: inside
		{Slot: 2, ID: 12, X: 1151, Y: 1000}, // 151 units: outside
	}}
}

func TestSplatThrow(t *testing.T) {
	g, _, h := newGame(t)
	h.players = socialHost().players
	p := engine.PlayerExt{Slot: 0, ID: 10, X: 1000, Y: 1000}
	g.OnPlayerJoin(ctxAt(h, 0), &p)

	g.HandleExtension(ctxAt(h, 0), &p, protocol.ExtSplatThrow, []byte{1, 0, 1})
	if got := len(h.to(0)); got != 2 { // PROFILE + SPLAT_EVT
		t.Fatalf("splat frames to thrower = %d, want 2", got)
	}
	if len(h.to(1)) != 1 {
		t.Fatal("near player did not get the splat")
	}
	if len(h.to(2)) != 0 {
		t.Fatal("player beyond 150 units got the splat")
	}
	f := decode(t, h.to(1)[0])
	if f.Opcode != protocol.ExtSplatEvt {
		t.Fatalf("opcode %#x, want SPLAT_EVT", f.Opcode)
	}
	if id := binary.LittleEndian.Uint32(f.Payload); id != 10 {
		t.Fatalf("splat from %d, want 10", id)
	}
	if f.Payload[12] != 1 || f.Payload[13] != 0 || f.Payload[14] != 1 {
		t.Fatalf("splat dir/kind = %v", f.Payload[12:])
	}
	if p.Emote != 4 {
		t.Fatalf("throw emote = %d, want 4", p.Emote)
	}

	// 1.5 s cooldown.
	g.HandleExtension(ctxAt(h, 1), &p, protocol.ExtSplatThrow, []byte{1, 0, 1})
	if len(h.to(0)) != 2 {
		t.Fatal("splat inside the cooldown")
	}
	g.HandleExtension(ctxAt(h, splatCooldown), &p, protocol.ExtSplatThrow, []byte{1, 0, 1})
	if len(h.to(0)) != 3 {
		t.Fatal("splat rejected after the cooldown")
	}
	// Bad trash kind.
	g.HandleExtension(ctxAt(h, 2*splatCooldown), &p, protocol.ExtSplatThrow, []byte{1, 0, 3})
	if len(h.to(0)) != 3 {
		t.Fatal("splat with trashKind 3 accepted")
	}
}

func TestChat(t *testing.T) {
	g, _, h := newGame(t)
	h.players = socialHost().players
	p := engine.PlayerExt{Slot: 0, ID: 10, X: 1000, Y: 1000}
	g.OnPlayerJoin(ctxAt(h, 0), &p)

	chat := func(tick uint32, text []byte) {
		payload := append([]byte{byte(len(text))}, text...)
		g.HandleExtension(ctxAt(h, tick), &p, protocol.ExtChat, payload)
	}

	// Invalid texts never set the cooldown.
	chat(0, []byte{0xff})            // invalid UTF-8
	chat(0, []byte("he\nlo"))        // control char
	chat(0, []byte("ring\x7f"))      // DEL
	chat(0, []byte{0xc2, 0x85})      // U+0085
	chat(0, nil)                     // empty
	chat(0, make([]byte, chatMax+1)) // too long
	if len(h.to(0)) != 1 || len(h.to(1)) != 0 {
		t.Fatalf("invalid chat was broadcast: thrower %d near %d", len(h.to(0)), len(h.to(1)))
	}

	chat(0, []byte("hello"))
	if len(h.to(1)) != 1 {
		t.Fatal("near player did not get the chat")
	}
	if len(h.to(2)) != 0 {
		t.Fatal("player beyond 150 units got the chat")
	}
	f := decode(t, h.to(1)[0])
	if f.Opcode != protocol.ExtChatEvt || binary.LittleEndian.Uint32(f.Payload) != 10 || string(f.Payload[5:]) != "hello" {
		t.Fatalf("chat frame = %#x %q", f.Opcode, f.Payload)
	}

	// 2 s cooldown.
	chat(1, []byte("again"))
	if len(h.to(1)) != 1 {
		t.Fatal("chat inside the cooldown")
	}
	chat(chatCooldown, []byte("again"))
	if len(h.to(1)) != 2 {
		t.Fatal("chat rejected after the cooldown")
	}

	// 120 valid bytes are the limit and are accepted.
	chat(2*chatCooldown, bytes.Repeat([]byte("a"), chatMax))
	if len(h.to(1)) != 3 {
		t.Fatal("120-byte chat rejected")
	}
}

func TestEmoteExpiry(t *testing.T) {
	g, _, h := newGame(t)
	p := engine.PlayerExt{Slot: 0, ID: 1}
	g.OnPlayerJoin(ctxAt(h, 0), &p)

	g.HandleExtension(ctxAt(h, 10), &p, protocol.ExtEmote, []byte{3})
	if p.Emote != 3 {
		t.Fatalf("emote = %d, want 3", p.Emote)
	}
	// 1 s cooldown: another EMOTE at 11 is ignored, at 30 accepted.
	g.HandleExtension(ctxAt(h, 11), &p, protocol.ExtEmote, []byte{5})
	if p.Emote != 3 {
		t.Fatalf("emote inside cooldown = %d", p.Emote)
	}

	view := []engine.PlayerExt{p}
	step := func(tick uint32) engine.PlayerExt {
		ctx := engine.TickContext{Tick: tick, Host: h, Players: view}
		g.OnTick(ctx)
		view[0] = ctx.Players[0]
		return view[0]
	}
	if got := step(10 + emoteTicks - 1); got.Emote != 3 {
		t.Fatalf("emote expired early: %d", got.Emote)
	}
	if got := step(10 + emoteTicks); got.Emote != 0 {
		t.Fatalf("emote did not expire: %d", got.Emote)
	}

	// USE emotes expire too (15-30 ticks).
	p = engine.PlayerExt{Slot: 1, ID: 2}
	g.OnPlayerJoin(ctxAt(h, 50), &p)
	g.OnUseReward(ctxAt(h, 50), &p, 4, 1000)
	until := g.emoteUntil[1]
	if until < 65 || until > 80 {
		t.Fatalf("USE emote deadline %d, want 15..30 ticks after 50", until)
	}
	view = []engine.PlayerExt{p}
	if got := step(until - 1); got.Emote != 5 {
		t.Fatalf("legendary emote expired early: %d", got.Emote)
	}
	if got := step(until); got.Emote != 0 {
		t.Fatalf("legendary emote did not expire: %d", got.Emote)
	}

	// Bad emote kinds are ignored.
	p.Emote = 0
	g.HandleExtension(ctxAt(h, 200), &p, protocol.ExtEmote, []byte{4})
	if p.Emote != 0 {
		t.Fatalf("emote 4 accepted: %d", p.Emote)
	}
}

// ---------------------------------------------------------------- heatmap

// TestHeatmapStaggeredDelivery checks one 100-tick sample goes out unchanged to
// every active player, split across 4 cohorts, with no single-tick flood.
func TestHeatmapStaggeredDelivery(t *testing.T) {
	g, _, h := newGame(t)
	players := make([]engine.PlayerExt, 8)
	for i := range players {
		players[i] = engine.PlayerExt{Slot: i, X: float32(i) * 1200, Y: 500}
	}
	deliver := func(tick uint32) map[int][]byte {
		h.sent = h.sent[:0]
		g.OnTick(engine.TickContext{Tick: tick, Host: h, Players: players})
		out := make(map[int][]byte, len(h.sent))
		for _, f := range h.sent {
			out[f.slot] = f.frame
		}
		return out
	}
	const periods = 2
	seen := make([]int, len(players))
	ref := make(map[uint32][]byte)
	for tick := uint32(0); tick < periods*heatmapEvery; tick++ {
		got := deliver(tick)
		cohort := tick % heatmapEvery
		if cohort >= heatmapCohorts {
			if len(got) != 0 {
				t.Fatalf("tick %d: %d heatmap frames outside the cohort window", tick, len(got))
			}
			continue
		}
		if want := len(players) / heatmapCohorts; len(got) != want {
			t.Fatalf("tick %d: %d heatmap frames, want one cohort of %d", tick, len(got), want)
		}
		sample := tick / heatmapEvery * heatmapEvery
		for slot, frame := range got {
			if slot&(heatmapCohorts-1) != int(cohort) {
				t.Fatalf("tick %d: slot %d sent in cohort %d", tick, slot, cohort)
			}
			f := decode(t, frame)
			if f.Opcode != protocol.ExtHeatmap || binary.LittleEndian.Uint32(f.Payload) != sample {
				t.Fatalf("tick %d: opcode %#x sample tick %d, want heatmap %d",
					tick, f.Opcode, binary.LittleEndian.Uint32(f.Payload), sample)
			}
			prev, ok := ref[sample]
			if !ok {
				ref[sample] = frame
			} else if !bytes.Equal(prev, frame) {
				t.Fatalf("tick %d: slot %d got a different frame for sample %d", tick, slot, sample)
			}
			seen[slot]++
		}
	}
	for slot, n := range seen {
		if n != periods {
			t.Fatalf("slot %d got the heatmap %d times over %d periods, want %d", slot, n, periods, periods)
		}
	}
	var want [256]byte
	BuildHeatmap(players, &want)
	if got := decode(t, ref[0]).Payload[4:]; !bytes.Equal(got, want[:]) {
		t.Fatal("delivered density differs from the sampled crowd")
	}
}

func TestHeatmapSaturates(t *testing.T) {
	var dst [256]byte
	players := make([]engine.PlayerExt, 300)
	for i := range players {
		players[i] = engine.PlayerExt{X: 100, Y: 100}
	}
	BuildHeatmap(players, &dst)
	if dst[0] != 255 {
		t.Fatalf("density = %d, want saturation at 255", dst[0])
	}
}

func TestOnTickDoesNotAllocate(t *testing.T) {
	g := New(terrain.Generate(1), 64)
	players := make([]engine.PlayerExt, 64)
	for i := range players {
		players[i] = engine.PlayerExt{Slot: i, X: float32(i) * 100, Y: 5000}
	}
	ctx := engine.TickContext{Host: nullHost{}, Players: players}
	var tick uint32
	n := testing.AllocsPerRun(1000, func() {
		tick += 100 // always take the heatmap path
		ctx.Tick = tick
		g.OnTick(ctx)
	})
	if n != 0 {
		t.Fatalf("OnTick allocates %v per call, want 0", n)
	}
}

// hatAttempt finds a deterministic attempt whose reward roll is a hat drop.
func hatAttempt(t *testing.T, m *terrain.Map, dumpsterID int, playerID uint32) (tick uint32, targets [pryStages]uint16) {
	t.Helper()
	for tick = 0; tick < 100000; tick++ {
		var hat bool
		targets, _, hat = pryWheel(dumpsterSeed(tick, playerID, uint8(dumpsterID)), m.Dumpsters[dumpsterID].Layer)
		if hat {
			return tick, targets
		}
	}
	t.Fatal("no hat-drop attempt found")
	return 0, targets
}

func TestHatDropDeterministic(t *testing.T) {
	g, m, h := newGame(t)
	d := m.Dumpsters[0]
	tick, targets := hatAttempt(t, m, 0, 1)
	p := engine.PlayerExt{Slot: 0, ID: 1, Layer: d.Layer, X: d.X, Y: d.Y}
	g.OnPlayerJoin(ctxAt(h, 0), &p)

	g.HandleExtension(ctxAt(h, tick), &p, protocol.ExtDumpsterStart, []byte{0})
	finish := protocol.AppendDumpsterFinish(nil, 0, targets[:])
	g.HandleExtension(ctxAt(h, tick+1), &p, protocol.ExtDumpsterFinish, finish[3:])

	frames := h.to(0)
	_, _, _, bonus := dumpRes(t, frames[len(frames)-2])
	if bonus != 1 {
		t.Fatalf("bonus hat = %d, want 1 (first unowned)", bonus)
	}
	if g.ownedHat[0]&(1<<1) == 0 {
		t.Fatal("dropped hat not added to the owned mask")
	}
	if _, _, owned, _ := profile(t, frames[len(frames)-1]); owned&(1<<1) == 0 {
		t.Fatalf("PROFILE owned mask = %X, want hat 1", owned)
	}

	// The same seed replays the same wheel.
	seed := dumpsterSeed(tick, 1, 0)
	t1, c1, h1 := pryWheel(seed, d.Layer)
	t2, c2, h2 := pryWheel(seed, d.Layer)
	if t1 != t2 || c1 != c2 || h1 != h2 {
		t.Fatal("pryWheel is not deterministic")
	}
}

func TestDuplicateHatCapsAgree(t *testing.T) {
	g, m, h := newGame(t)
	d := m.Dumpsters[0]
	tick, targets := hatAttempt(t, m, 0, 5)
	p := engine.PlayerExt{Slot: 0, ID: 5, Layer: d.Layer, X: d.X, Y: d.Y}
	g.OnPlayerJoin(ctxAt(h, 0), &p)
	g.ownedHat[0] = 0xFE // every hat owned: the drop becomes bonus Caps

	g.HandleExtension(ctxAt(h, tick), &p, protocol.ExtDumpsterStart, []byte{0})
	finish := protocol.AppendDumpsterFinish(nil, 0, targets[:])
	g.HandleExtension(ctxAt(h, tick+1), &p, protocol.ExtDumpsterFinish, finish[3:])

	frames := h.to(0)
	_, _, reward, bonus := dumpRes(t, frames[len(frames)-2])
	if bonus != 0 {
		t.Fatalf("bonus hat = %d, want 0 with every hat owned", bonus)
	}
	_, base, _ := pryWheel(dumpsterSeed(tick, 5, 0), d.Layer)
	if want := base + duplicateHatCaps; reward != want {
		t.Fatalf("DUMPSTER_RES reward = %d, want %d", reward, want)
	}
	if p.Caps != uint64(reward) {
		t.Fatalf("Caps = %d, want the same %d as DUMPSTER_RES", p.Caps, reward)
	}
	if caps, _, _, _ := profile(t, frames[len(frames)-1]); caps != uint64(reward) {
		t.Fatalf("PROFILE Caps = %d, want %d", caps, reward)
	}
}

func TestJoinResetsReusedSlot(t *testing.T) {
	g, m, h := newGame(t)
	p := engine.PlayerExt{Slot: 0, ID: 1, X: m.Hideouts[0].X, Y: m.Hideouts[0].Y}
	g.OnPlayerJoin(ctxAt(h, 0), &p)
	p.Caps = 1000
	g.HandleExtension(ctxAt(h, 0), &p, protocol.ExtShopBuy, []byte{1, 1})
	g.HandleExtension(ctxAt(h, 0), &p, protocol.ExtSplatThrow, []byte{1, 0, 0})
	g.HandleExtension(ctxAt(h, 0), &p, protocol.ExtEmote, []byte{3})
	d := m.Dumpsters[0]
	p.Layer, p.X, p.Y = d.Layer, d.X, d.Y
	g.HandleExtension(ctxAt(h, 0), &p, protocol.ExtDumpsterStart, []byte{0})
	if g.ownedHat[0] == 0 || !g.dumpActive[0] || g.splatReady[0] == 0 || g.emoteUntil[0] == 0 {
		t.Fatalf("setup did not stick: owned %X active %v splat %d emote %d",
			g.ownedHat[0], g.dumpActive[0], g.splatReady[0], g.emoteUntil[0])
	}

	// The slot is recycled by a new player: no extension state survives.
	p = engine.PlayerExt{Slot: 0, ID: 2}
	g.OnPlayerJoin(ctxAt(h, 100), &p)
	if p.Caps != 0 || g.ownedHat[0] != 0 || g.dumpActive[0] {
		t.Fatalf("reused slot kept: caps %d owned %X active %v", p.Caps, g.ownedHat[0], g.dumpActive[0])
	}
	if g.dumpReady[0] != 0 || g.splatReady[0] != 0 || g.emoteReady[0] != 0 || g.chatReady[0] != 0 || g.emoteUntil[0] != 0 {
		t.Fatalf("reused slot kept cooldowns: %d %d %d %d emote %d",
			g.dumpReady[0], g.splatReady[0], g.emoteReady[0], g.chatReady[0], g.emoteUntil[0])
	}
}
