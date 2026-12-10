// Package game is the Trash Panda Tycoon domain rules on top of the core
// contract: Caps, the Trash King shop, the Gold Dumpster lid-prying minigame,
// social broadcasts and the crowd heatmap (SPEC.md §4.3).
//
// The engine owns movement, layers and the core flags byte; this package owns
// the extension opcodes 0xA1-0xA7 and the per-player extension state that the
// core does not carry (owned hats, cooldowns, the active dumpster attempt).
package game

import (
	"encoding/binary"
	"unicode"
	"unicode/utf8"

	"trash-panda/internal/engine"
	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
)

const (
	// Interaction radii in world units (SPEC.md §3, §4.3).
	hideoutRadius  = 100.0
	dumpsterRadius = 80.0
	socialRadius   = 150.0 // splat and chat broadcast

	// Cooldowns in 20 Hz ticks.
	dumpsterCooldown = 300 // 15 s
	splatCooldown    = 30  // 1.5 s
	emoteCooldown    = 20  // 1 s
	chatCooldown     = 40  // 2 s

	// dumpsterPressWindow is the client's press window: 300 ticks at 60 Hz
	// (5 s). dumpsterServerTicks allows the same 5 s plus 1 s of network grace
	// on the 20 Hz server clock.
	dumpsterPressWindow = 300
	dumpsterServerTicks = 120

	// The 3-stage timing wheel: one stage per 90 ticks, a green zone of
	// ±pryWindow around each target, derived from the attempt seed.
	pryStages     = 3
	pryStageTicks = 90
	pryWindow     = 8

	// Emote lifetimes in ticks.
	emoteMinTicks   = 15
	emoteSpread     = 16 // 15..30 ticks
	emoteTicks      = 20
	dumpsterWinTick = 20

	hatDropPercent   = 10
	duplicateHatCaps = 100

	chatMax = 120

	// Heatmap: 16x16 cells over the 10000-unit world, saturating at 255, and
	// sampled every heatmapEvery ticks, then delivered over heatmapCohorts
	// consecutive ticks so the burst is split 4 ways.
	heatCells      = 16
	heatCellSize   = terrain.WorldSize / heatCells
	heatmapEvery   = 100
	heatmapCohorts = 4
)

// hatCost is indexed by hat id (0 = none, 1..7), in Caps (SPEC.md §4.1).
var hatCost = [8]uint64{0, 50, 100, 150, 250, 400, 600, 1500}

// layerCost is indexed by layer (2 Sewer, 3 Rooftop), in Caps.
var layerCost = [4]uint64{0, 0, 150, 600}

// Game implements engine.Rules for Trash Panda Tycoon. Per-player extension
// state is indexed by engine slot; OnPlayerJoin resets a slot, so a reused
// slot never inherits stale state.
type Game struct {
	m *terrain.Map

	ownedHat   []uint8  // bit k = hat k owned
	emoteUntil []uint32 // tick the current emote expires at
	dumpReady  []uint32 // tick the next dumpster attempt is allowed
	splatReady []uint32
	emoteReady []uint32
	chatReady  []uint32

	dumpActive []bool
	dumpID     []uint8
	dumpSeed   []uint32
	dumpStart  []uint32

	frame   []byte // outbound frame scratch, reused for every send
	density [256]byte
	// heat holds the 100-tick HEATMAP frame; the same bytes go to every
	// cohort across the 4 delivery ticks.
	heat [263]byte
}

var _ engine.Rules = (*Game)(nil)

// New builds the game rules over the static landmarks of m. maxPlayers must
// match the engine's Config.MaxPlayers; values below 1 fall back to the
// engine's default.
func New(m *terrain.Map, maxPlayers int) *Game {
	if maxPlayers < 1 {
		maxPlayers = 65536
	}
	return &Game{
		m:          m,
		ownedHat:   make([]uint8, maxPlayers),
		emoteUntil: make([]uint32, maxPlayers),
		dumpReady:  make([]uint32, maxPlayers),
		splatReady: make([]uint32, maxPlayers),
		emoteReady: make([]uint32, maxPlayers),
		chatReady:  make([]uint32, maxPlayers),
		dumpActive: make([]bool, maxPlayers),
		dumpID:     make([]uint8, maxPlayers),
		dumpSeed:   make([]uint32, maxPlayers),
		dumpStart:  make([]uint32, maxPlayers),
		frame:      make([]byte, 0, 300),
	}
}

// OnPlayerJoin initializes the extension state of a fresh player and sends
// their first PROFILE.
func (g *Game) OnPlayerJoin(ctx engine.TickContext, p *engine.PlayerExt) {
	s := p.Slot
	p.Caps = 0
	p.UnlockedLayerMask = g.m.Free
	p.Hat, p.Emote = 0, 0
	g.ownedHat[s] = 0
	g.emoteUntil[s] = 0
	g.dumpReady[s] = 0
	g.splatReady[s] = 0
	g.emoteReady[s] = 0
	g.chatReady[s] = 0
	g.dumpActive[s] = false
	g.sendProfile(ctx, p)
}

// OnUseReward credits the USE reward to Caps (Core Balance is the engine's and
// stays untouched), refreshes PROFILE and plays the find emote.
func (g *Game) OnUseReward(ctx engine.TickContext, p *engine.PlayerExt, outcome uint16, reward uint64) {
	p.Caps += reward
	g.sendProfile(ctx, p)
	emote := uint8(1) // Scavenging
	if outcome >= 3 {
		emote = 5 // Victory Cheer for epic, legendary and mythic finds
	}
	g.setEmote(ctx, p, emote, emoteMinTicks+uint32((ctx.Tick+uint32(p.Slot))%emoteSpread))
}

// HandleExtension dispatches one client extension frame (0xA1-0xA6).
func (g *Game) HandleExtension(ctx engine.TickContext, p *engine.PlayerExt, opcode uint8, payload []byte) {
	switch opcode {
	case protocol.ExtDumpsterStart:
		g.dumpsterStart(ctx, p, payload)
	case protocol.ExtDumpsterFinish:
		g.dumpsterFinish(ctx, p, payload)
	case protocol.ExtShopBuy:
		g.shopBuy(ctx, p, payload)
	case protocol.ExtSplatThrow:
		g.splatThrow(ctx, p, payload)
	case protocol.ExtEmote:
		g.emote(ctx, p, payload)
	case protocol.ExtChat:
		g.chat(ctx, p, payload)
	}
}

// OnTick expires finished emotes and broadcasts the crowd heatmap every 100
// ticks. The engine commits emote changes before encoding STATE.
func (g *Game) OnTick(ctx engine.TickContext) {
	for i := range ctx.Players {
		p := &ctx.Players[i]
		if p.Emote != 0 && g.emoteUntil[p.Slot] <= ctx.Tick {
			p.Emote = 0
			g.emoteUntil[p.Slot] = 0
		}
	}
	cohort := ctx.Tick % heatmapEvery
	if cohort >= heatmapCohorts {
		return
	}
	if cohort == 0 {
		BuildHeatmap(ctx.Players, &g.density)
		protocol.AppendHeatmap(g.heat[:0], ctx.Tick, &g.density)
	}
	// Every active slot has exactly one cohort, so each player gets the same
	// sampled frame once per period, spread over 4 ticks.
	for i := range ctx.Players {
		p := &ctx.Players[i]
		if p.Slot&(heatmapCohorts-1) == int(cohort) {
			ctx.Host.Send(p.Slot, g.heat[:])
		}
	}
}

// ---------------------------------------------------------------- shop

func (g *Game) shopBuy(ctx engine.TickContext, p *engine.PlayerExt, payload []byte) {
	if len(payload) != 2 || !g.nearHideout(p.X, p.Y) {
		return
	}
	itemType, itemID := payload[0], payload[1]
	switch itemType {
	case 0: // Layer Pass
		if itemID < 2 || itemID > 3 {
			return
		}
		bit := uint8(1) << itemID
		if p.UnlockedLayerMask&bit != 0 || p.Caps < layerCost[itemID] {
			return
		}
		p.Caps -= layerCost[itemID]
		p.UnlockedLayerMask |= bit
		g.sendProfile(ctx, p)
	case 1: // Buy hat (and wear it)
		if itemID < 1 || itemID > 7 {
			return
		}
		if g.ownedHat[p.Slot]&(1<<itemID) == 0 {
			if p.Caps < hatCost[itemID] {
				return
			}
			p.Caps -= hatCost[itemID]
			g.ownedHat[p.Slot] |= 1 << itemID
		}
		p.Hat = itemID
		g.sendProfile(ctx, p)
	case 2: // Wear an owned hat, 0 = none
		if itemID > 7 || (itemID != 0 && g.ownedHat[p.Slot]&(1<<itemID) == 0) {
			return
		}
		p.Hat = itemID
		g.sendProfile(ctx, p)
	}
}

func (g *Game) nearHideout(x, y float32) bool {
	for i := range g.m.Hideouts {
		h := &g.m.Hideouts[i]
		if within(x, y, h.X, h.Y, hideoutRadius) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- dumpster

func (g *Game) dumpsterStart(ctx engine.TickContext, p *engine.PlayerExt, payload []byte) {
	if len(payload) != 1 {
		return
	}
	id := int(payload[0])
	if id >= len(g.m.Dumpsters) || ctx.Tick < g.dumpReady[p.Slot] {
		return
	}
	if g.dumpActive[p.Slot] {
		if ctx.Tick-g.dumpStart[p.Slot] <= dumpsterServerTicks {
			return
		}
		g.dumpActive[p.Slot] = false // abandoned attempt
	}
	d := &g.m.Dumpsters[id]
	if d.Layer != p.Layer || !within(p.X, p.Y, d.X, d.Y, dumpsterRadius) {
		return
	}
	seed := dumpsterSeed(ctx.Tick, p.ID, uint8(id))
	g.dumpActive[p.Slot] = true
	g.dumpID[p.Slot] = uint8(id)
	g.dumpSeed[p.Slot] = seed
	g.dumpStart[p.Slot] = ctx.Tick
	g.dumpReady[p.Slot] = ctx.Tick + dumpsterCooldown
	g.setEmote(ctx, p, 2, dumpsterServerTicks)
	ctx.Host.Send(p.Slot, protocol.AppendDumpsterRes(g.frame[:0], 0, uint8(id), seed, 0))
}

// dumpsterSeed derives the attempt seed from tick, player and dumpster so a
// replay of the same inputs is identical on server and client.
func dumpsterSeed(tick, playerID uint32, dumpsterID uint8) uint32 {
	r := terrain.SplitMix64{State: uint64(playerID)<<32 ^ uint64(tick)*0x9E3779B97F4A7C15 ^ uint64(dumpsterID)}
	return uint32(r.Next())
}

func (g *Game) dumpsterFinish(ctx engine.TickContext, p *engine.PlayerExt, payload []byte) {
	if len(payload) < 3 {
		return
	}
	id := int(payload[0])
	n := int(binary.LittleEndian.Uint16(payload[1:]))
	if len(payload) != 3+2*n || n > dumpsterPressWindow {
		return
	}
	if !g.dumpActive[p.Slot] || int(g.dumpID[p.Slot]) != id {
		return
	}
	g.dumpActive[p.Slot] = false
	fail := func() {
		p.Emote = 0
		g.emoteUntil[p.Slot] = 0
		ctx.Host.Send(p.Slot, protocol.AppendDumpsterRes(g.frame[:0], 2, uint8(id), 0, 0))
	}
	if ctx.Tick-g.dumpStart[p.Slot] > dumpsterServerTicks {
		fail()
		return
	}
	presses := payload[3:]
	prev := -1
	for i := 0; i < n; i++ {
		t := int(binary.LittleEndian.Uint16(presses[2*i:]))
		if t > dumpsterPressWindow || t <= prev {
			fail()
			return
		}
		prev = t
	}
	targets, caps, hatRoll := pryWheel(g.dumpSeed[p.Slot], g.m.Dumpsters[id].Layer)
	if n != pryStages {
		fail()
		return
	}
	for i := 0; i < pryStages; i++ {
		t := int(binary.LittleEndian.Uint16(presses[2*i:]))
		if t < int(targets[i])-pryWindow || t > int(targets[i])+pryWindow {
			fail()
			return
		}
	}
	bonusHat := uint8(0)
	if hatRoll {
		if hat := lowestUnowned(g.ownedHat[p.Slot]); hat != 0 {
			g.ownedHat[p.Slot] |= 1 << hat
			bonusHat = hat
		} else {
			caps += duplicateHatCaps
		}
	}
	p.Caps += uint64(caps)
	g.setEmote(ctx, p, 5, dumpsterWinTick)
	ctx.Host.Send(p.Slot, protocol.AppendDumpsterRes(g.frame[:0], 1, uint8(id), caps, bonusHat))
	g.sendProfile(ctx, p)
}

// pryWheel derives the three stage targets and the reward draws from one
// SplitMix64 stream, so the client can replay the wheel from the seed.
func pryWheel(seed uint32, layer uint8) (targets [pryStages]uint16, caps uint32, hatRoll bool) {
	r := terrain.SplitMix64{State: uint64(seed)}
	for i := range targets {
		targets[i] = uint16(i*pryStageTicks + 15 + int(r.Below(60)))
	}
	if layer >= 2 {
		caps = 150 + r.Below(151) // Sewer and Rooftop pay better
	} else {
		caps = 50 + r.Below(101)
	}
	return targets, caps, r.Below(100) < hatDropPercent
}

func lowestUnowned(mask uint8) uint8 {
	for h := uint8(1); h <= 7; h++ {
		if mask&(1<<h) == 0 {
			return h
		}
	}
	return 0
}

// ---------------------------------------------------------------- social

func (g *Game) splatThrow(ctx engine.TickContext, p *engine.PlayerExt, payload []byte) {
	if len(payload) != 3 || payload[2] > 2 || (payload[0] == 0 && payload[1] == 0) || ctx.Tick < g.splatReady[p.Slot] {
		return
	}
	g.splatReady[p.Slot] = ctx.Tick + splatCooldown
	g.setEmote(ctx, p, 4, emoteTicks)
	frame := protocol.AppendSplatEvt(g.frame[:0], p.ID, p.X, p.Y, int8(payload[0]), int8(payload[1]), payload[2])
	ctx.Host.Broadcast(p.X, p.Y, socialRadius, frame)
}

func (g *Game) emote(ctx engine.TickContext, p *engine.PlayerExt, payload []byte) {
	if len(payload) != 1 || (payload[0] != 3 && payload[0] != 5) || ctx.Tick < g.emoteReady[p.Slot] {
		return
	}
	g.emoteReady[p.Slot] = ctx.Tick + emoteCooldown
	g.setEmote(ctx, p, payload[0], emoteTicks)
}

func (g *Game) chat(ctx engine.TickContext, p *engine.PlayerExt, payload []byte) {
	if len(payload) < 1 {
		return
	}
	n := int(payload[0])
	if n < 1 || n > chatMax || len(payload) != 1+n || ctx.Tick < g.chatReady[p.Slot] {
		return
	}
	text := payload[1:]
	if !utf8.Valid(text) {
		return
	}
	for _, r := range string(text) {
		if unicode.IsControl(r) {
			return
		}
	}
	g.chatReady[p.Slot] = ctx.Tick + chatCooldown
	frame := protocol.AppendChatEvt(g.frame[:0], p.ID, string(text))
	ctx.Host.Broadcast(p.X, p.Y, socialRadius, frame)
}

// ---------------------------------------------------------------- helpers

func (g *Game) sendProfile(ctx engine.TickContext, p *engine.PlayerExt) {
	frame := protocol.AppendProfile(g.frame[:0], p.Caps, p.UnlockedLayerMask, g.ownedHat[p.Slot], p.Hat)
	ctx.Host.Send(p.Slot, frame)
}

func (g *Game) setEmote(ctx engine.TickContext, p *engine.PlayerExt, emote uint8, ticks uint32) {
	p.Emote = emote
	g.emoteUntil[p.Slot] = ctx.Tick + ticks
}

func within(x, y, tx, ty, r float32) bool {
	dx, dy := x-tx, y-ty
	return dx*dx+dy*dy <= r*r
}

// BuildHeatmap fills dst with the 16x16 world crowd density: one byte per
// 625x625-unit cell, saturating at 255.
func BuildHeatmap(players []engine.PlayerExt, dst *[256]byte) {
	*dst = [256]byte{}
	for i := range players {
		cx := int(players[i].X) / heatCellSize
		cy := int(players[i].Y) / heatCellSize
		if cx < 0 {
			cx = 0
		}
		if cy < 0 {
			cy = 0
		}
		if cx > heatCells-1 {
			cx = heatCells - 1
		}
		if cy > heatCells-1 {
			cy = heatCells - 1
		}
		idx := cy*heatCells + cx
		if dst[idx] < 255 {
			dst[idx]++
		}
	}
}
