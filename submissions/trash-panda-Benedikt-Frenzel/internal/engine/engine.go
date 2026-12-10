// Package engine is the single-writer 20 Hz core simulation. It owns the SoA
// player state, the counting-sort spatial grid and the parallel AOI fan-out,
// and speaks the core contract (movement, USE, LAYER, HOTSPOT) over the
// transport seam.
package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"runtime"
	"strconv"
	"sync"
	"time"

	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

const (
	// AOI visibility radii (docs/CORE.md -> What every player sees).
	aoiRadius = 150.0
	// aoiKeep keeps a 1-unit hysteresis band, (150, 151], inside the 150-155
	// spec window, so stationary 151..155 far-ring pairs age out on their next
	// 4-tick cycle (~5.1% smaller kept circle area).
	aoiKeep     = 151.0
	nearRadius  = 50.0
	farEvery    = 4
	aoiRadius2  = aoiRadius * aoiRadius
	aoiKeep2    = aoiKeep * aoiKeep
	nearRadius2 = nearRadius * nearRadius

	// hotspotEvery is the 60 s hotspot schedule and hotspotRadius its circle.
	hotspotEvery  = 1200
	hotspotRadius = 200.0

	// USE odds and rewards, locked to data/core.json (weights sum to 1000).
	useTotalWeight = 1000
	useCooldown    = 20

	// STATE frames carry one datagram's worth of records (9-byte header), so
	// the transport never resplits them; LEAVE must stay inside one reliable
	// message.
	stateFrameRecords = (protocol.DGramMax - protocol.DataHdr - 9) / protocol.StateRecordSize
	leaveChunk        = 256

	// REJECT reasons (docs/PROTOCOL.md -> core frames).
	rejectBadState    = 1
	rejectTooSoon     = 15
	rejectLayer       = 16
	rejectLayerLocked = 17
)

var (
	useWeights = [6]uint32{600, 250, 100, 40, 9, 1}
	useRewards = [6]uint64{1, 5, 25, 100, 1000, 10000}
)

// Config tunes one Engine. The zero value is the production default.
type Config struct {
	// MaxPlayers is the number of preallocated player slots (default 65,536).
	MaxPlayers int
	// Workers is the fan-out worker-pool size (default runtime.NumCPU(), capped at 16).
	Workers int
	// HotspotSeed seeds the core hotspot path and the simulation RNG.
	HotspotSeed uint64
	// TickRate is the simulation rate in Hz (default 20, i.e. 50 ms ticks).
	TickRate int
}

func (c Config) withDefaults() Config {
	if c.MaxPlayers <= 0 {
		c.MaxPlayers = 65536
	}
	if c.Workers <= 0 {
		c.Workers = runtime.NumCPU()
	}
	c.Workers = min(c.Workers, transport.MaxPorts)
	if c.TickRate <= 0 {
		c.TickRate = 20
	}
	return c
}

// TickContext is what the optional game rules know about the current tick.
type TickContext struct {
	Tick uint32
	Now  time.Time
	// Host queues extension frames and reaches other players.
	Host ExtHost
	// Players is the joined-player view handed to OnTick. The rules may edit
	// it in place; the engine commits the changes before encoding STATE. It is
	// nil in every other callback.
	Players []PlayerExt
}

// ExtHost is the engine half of the game extension seam: the outbound frames a
// Rules implementation may queue on the reliable lane.
type ExtHost interface {
	// Send queues frame for the joined player in slot.
	Send(slot int, frame []byte)
	// Broadcast queues frame for every joined player within radius of (x, y).
	Broadcast(x, y, radius float32, frame []byte)
	// BroadcastAll queues frame for every joined player.
	BroadcastAll(frame []byte)
}

// pendingBroadcast is one queued ExtHost.Broadcast. The frame bytes live in
// Engine.bcastArena because the game reuses its own frame scratch.
type pendingBroadcast struct {
	x, y, radius float32
	off, n       int
}

// PlayerExt is a view of one player handed to Rules for a single call. Fields
// a call may change (UnlockedLayerMask, Hat, Emote, Caps) are copied back.
type PlayerExt struct {
	Slot              int
	ID                uint32
	X, Y              float32
	Layer             uint8
	Hat               uint8
	Emote             uint8
	UnlockedLayerMask uint8
	Balance           uint64
	Caps              uint64
}

// Rules is the optional game seam (SPEC.md §2 Module 5). The engine works
// with a nil Rules; internal/game plugs in later without touching the engine.
type Rules interface {
	OnPlayerJoin(ctx TickContext, p *PlayerExt)
	OnUseReward(ctx TickContext, p *PlayerExt, outcome uint16, reward uint64)
	HandleExtension(ctx TickContext, p *PlayerExt, opcode uint8, payload []byte)
	OnTick(ctx TickContext)
}

// Engine is the simulation. One goroutine calls StepTick; the fan-out pool
// reads the tick's immutable snapshot in parallel.
type Engine struct {
	cfg   Config
	m     *terrain.Map
	tx    transport.Transport
	rules Rules

	tick      uint32
	now       time.Time
	rng       terrain.SplitMix64
	hotspot   terrain.HotspotPath
	hotPeriod uint32
	nextID    uint32

	// Struct of arrays, one entry per player slot.
	session   []uint32
	id        []uint32
	joined    []bool
	x, y      []float32
	dx, dy    []float32
	layer     []uint8
	unlocked  []uint8
	hat       []uint8
	emote     []uint8
	flags     []uint8
	balance   []uint64
	caps      []uint64
	lastUse   []uint32
	used      []bool
	moveSeq   []uint32
	names     []string
	vis       [][]uint64 // sorted (id<<32 | slot), visible last tick
	rel       [][]byte   // this tick's reliable frames
	activePos []int32

	slotOf   *slotTable
	free     []int32
	nextSlot int32
	active   []int32

	grid spatialGrid
	// extScratch is the per-tick joined-player view handed to Rules.OnTick.
	extScratch []PlayerExt
	// bcasts are this tick's queued broadcasts, flushed over the grid; their
	// frame bytes live in bcastArena.
	bcasts     []pendingBroadcast
	bcastArena []byte

	inBuf []transport.InboundEvent

	workers   []*fanWorker
	fanWG     sync.WaitGroup
	poolWG    sync.WaitGroup
	closeOnce sync.Once
}

// New builds an engine over a terrain map and a transport. rules may be nil.
func New(cfg Config, m *terrain.Map, tx transport.Transport, rules Rules) *Engine {
	cfg = cfg.withDefaults()
	n := cfg.MaxPlayers
	e := &Engine{
		cfg:   cfg,
		m:     m,
		tx:    tx,
		rules: rules,
		rng:   terrain.SplitMix64{State: cfg.HotspotSeed ^ 0xD1B54A32D192ED03},

		session:   make([]uint32, n),
		id:        make([]uint32, n),
		joined:    make([]bool, n),
		x:         make([]float32, n),
		y:         make([]float32, n),
		dx:        make([]float32, n),
		dy:        make([]float32, n),
		layer:     make([]uint8, n),
		unlocked:  make([]uint8, n),
		hat:       make([]uint8, n),
		emote:     make([]uint8, n),
		flags:     make([]uint8, n),
		balance:   make([]uint64, n),
		caps:      make([]uint64, n),
		lastUse:   make([]uint32, n),
		used:      make([]bool, n),
		moveSeq:   make([]uint32, n),
		names:     make([]string, n),
		vis:       make([][]uint64, n),
		rel:       make([][]byte, n),
		activePos: make([]int32, n),
		slotOf:    newSlotTable(n),
		free:      make([]int32, 0, n),
		active:    make([]int32, 0, n),
		grid:      newGrid(n),

		nextID: 1,
	}
	if rules != nil {
		e.extScratch = make([]PlayerExt, n)
	}
	e.hotspot = m.NewHotspotPath(cfg.HotspotSeed)
	e.workers = make([]*fanWorker, cfg.Workers)
	// A viewer's index/record scratch holds every active player at worst, so
	// size it once: growing it during the first packed tick would allocate.
	unrelCap := n*protocol.StateRecordSize + (n/stateFrameRecords+1)*9 + 32
	// Even a skewed socket hash stays under this in practice; a larger batch
	// grows the slice once and the capacity then holds.
	slotCap := max(16, n/cfg.Workers+16)
	for i := range e.workers {
		e.workers[i] = &fanWorker{
			id:     i,
			start:  make(chan struct{}, 1),
			slots:  make([]int32, 0, slotCap),
			stamp:  make([]uint64, n),
			next:   make([]uint64, 0, 64),
			leaves: make([]uint32, 0, 64),
			idx:    make([]uint32, 0, n),
			unrel:  make([]byte, 0, unrelCap),
		}
	}
	if cfg.Workers > 1 {
		e.poolWG.Add(len(e.workers))
		for _, w := range e.workers {
			go e.fanLoop(w)
		}
	}
	return e
}

// Close stops the fan-out pool and waits for its goroutines. It is idempotent
// and must not run concurrently with StepTick.
func (e *Engine) Close() {
	e.closeOnce.Do(func() {
		for _, w := range e.workers {
			close(w.start)
		}
		e.poolWG.Wait()
	})
}

// Run drives StepTick at the configured tick rate until ctx is done. Ticks run
// on absolute deadlines, so a slow tick is followed by catch-up instead of a
// permanent drift; more than a second behind resets the schedule.
func (e *Engine) Run(ctx context.Context) error {
	defer e.Close()
	period := time.Second / time.Duration(e.cfg.TickRate)
	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C // Reset is only safe on a stopped, drained timer.
	next := time.Now().Add(period)
	report := time.Now()
	var sum, worst time.Duration
	var ticks, late int
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if wait := time.Until(next); wait > 0 {
			timer.Reset(wait)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
			}
		}
		start := time.Now()
		e.StepTick(start)
		d := time.Since(start)
		sum += d
		ticks++
		if d > worst {
			worst = d
		}
		if d > period {
			late++
		}
		if now := time.Now(); now.Sub(report) >= 5*time.Second {
			var sendStats string
			if tx, ok := e.tx.(interface {
				SendStats() (dropped, errs uint64)
				SendWaitStats() (waits, nanos uint64)
			}); ok {
				drops, errs := tx.SendStats()
				waits, nanos := tx.SendWaitStats()
				sendStats = fmt.Sprintf(" | drops %d | errs %d | waits %d | wait_ms %.3f",
					drops, errs, waits, float64(nanos)/float64(time.Millisecond))
			}
			log.Printf("tick %d | players %d | avg %.2fms | worst %.2fms | late %d%s",
				e.tick, len(e.active), float64(sum.Microseconds())/float64(ticks)/1e3,
				float64(worst.Microseconds())/1e3, late, sendStats)
			sum, worst, ticks, late, report = 0, 0, 0, 0, now
		}
		next = nextTick(next, period, time.Now())
	}
}

// nextTick advances the deadline like crates/server/src/game.rs:1570-1578: keep
// the 20 Hz grid when slightly behind, give up on catching up past one second.
func nextTick(next time.Time, period time.Duration, now time.Time) time.Time {
	next = next.Add(period)
	if now.Sub(next) > time.Second {
		return now
	}
	return next
}

// Tick returns the current tick number.
func (e *Engine) Tick() uint32 { return e.tick }

// StepTick advances the simulation by exactly one tick.
func (e *Engine) StepTick(now time.Time) {
	e.now = now
	for _, s := range e.active {
		e.rel[s] = e.rel[s][:0]
	}
	// Move the hotspot before draining input so a player joining on a jump
	// tick is welcomed with the new position, not the old one and then a jump.
	if k := e.tick / hotspotEvery; k != e.hotPeriod {
		e.jumpHotspot(k)
	}
	evs := e.tx.DrainInbound(e.inBuf)
	for i := range evs {
		ev := &evs[i]
		switch ev.Kind {
		case transport.EventConnect:
			e.onConnect(ev.Session)
		case transport.EventMessage:
			e.onMessage(ev.Session, ev.Opcode, ev.Payload)
		case transport.EventDisconnect:
			e.onDisconnect(ev.Session)
		}
	}
	e.inBuf = evs[:0]

	e.tx.Tick(now)
	if e.tick%uint32(e.cfg.TickRate) == 0 {
		e.sweepPending()
	}
	e.move()
	e.grid.build(e)
	e.flushBroadcasts()
	if e.rules != nil {
		e.tickRules()
		// OnTick may expire an emote or change a hat after the grid encoded
		// this tick's STATE records; refresh their flags before fan-out.
		e.grid.refreshFlags(e)
	}
	e.fanout()
	e.tick++
}

// tickRules hands the rules the joined-player view and commits what OnTick
// changed (emote expiry) before STATE records are encoded.
func (e *Engine) tickRules() {
	ps := e.extScratch[:len(e.active)]
	for i, s := range e.active {
		ps[i] = e.playerExt(s)
	}
	ctx := e.tickCtx()
	ctx.Players = ps
	e.rules.OnTick(ctx)
	for i := range ps {
		e.applyExt(int32(ps[i].Slot), &ps[i])
	}
}

// sweepPending drops sessions that connected but never sent HELLO after 5 s.
func (e *Engine) sweepPending() {
	limit := uint32(5 * e.cfg.TickRate)
	for s := int32(0); s < e.nextSlot; s++ {
		if e.session[s] == 0 || e.joined[s] || e.tick-e.lastUse[s] < limit {
			continue
		}
		session := e.session[s]
		e.tx.DropSession(session)
		e.onDisconnect(session)
	}
}

func (e *Engine) tickCtx() TickContext {
	return TickContext{Tick: e.tick, Now: e.now, Host: e}
}

// ---------------------------------------------------------------- players

func (e *Engine) allocSlot() (int32, bool) {
	if n := len(e.free); n > 0 {
		s := e.free[n-1]
		e.free = e.free[:n-1]
		return s, true
	}
	if e.nextSlot >= int32(e.cfg.MaxPlayers) {
		return 0, false
	}
	s := e.nextSlot
	e.nextSlot++
	return s, true
}

func (e *Engine) onConnect(session uint32) {
	if _, ok := e.slotOf.get(session); ok {
		return
	}
	slot, ok := e.allocSlot()
	if !ok {
		e.tx.DropSession(session)
		return
	}
	e.session[slot] = session
	e.joined[slot] = false
	e.lastUse[slot] = e.tick // HELLO deadline starts at connect
	e.slotOf.put(session, slot)
}

func (e *Engine) onDisconnect(session uint32) {
	slot, ok := e.slotOf.get(session)
	if !ok {
		return
	}
	e.slotOf.del(session)
	if e.joined[slot] {
		e.removeActive(slot)
	}
	e.session[slot] = 0
	e.id[slot] = 0
	e.joined[slot] = false
	e.names[slot] = ""
	e.vis[slot] = e.vis[slot][:0]
	e.rel[slot] = e.rel[slot][:0]
	e.free = append(e.free, slot)
}

func (e *Engine) removeActive(slot int32) {
	i := e.activePos[slot]
	last := int32(len(e.active) - 1)
	moved := e.active[last]
	e.active[i] = moved
	e.activePos[moved] = i
	e.active = e.active[:last]
}

func (e *Engine) join(slot int32, payload []byte) {
	if e.nextID == 0 {
		e.nextID = 1
	}
	id := e.nextID
	e.nextID++
	x, y := e.m.RandomSpawn(&e.rng)
	e.joined[slot] = true
	e.id[slot] = id
	e.x[slot], e.y[slot] = x, y
	e.dx[slot], e.dy[slot] = 0, 0
	e.layer[slot] = 0
	e.unlocked[slot] = e.m.Free
	e.hat[slot], e.emote[slot] = 0, 0
	e.flags[slot] = protocol.PackFlags(0, 0, 0)
	e.balance[slot], e.caps[slot] = 0, 0
	e.lastUse[slot], e.used[slot] = 0, false
	e.moveSeq[slot] = 0
	e.names[slot] = cleanName(payload, id)
	e.vis[slot] = e.vis[slot][:0]
	e.rel[slot] = e.rel[slot][:0]
	e.active = append(e.active, slot)
	e.activePos[slot] = int32(len(e.active) - 1)
	e.rel[slot] = protocol.AppendWelcome(e.rel[slot], id, e.tick, x, y, e.names[slot])
	hx, hy := e.hotspot.At()
	e.rel[slot] = protocol.AppendHotspot(e.rel[slot], e.tick, hx, hy, hotspotRadius)
	if e.rules != nil {
		p := e.playerExt(slot)
		e.rules.OnPlayerJoin(e.tickCtx(), &p)
		e.applyExt(slot, &p)
	}
}

func (e *Engine) playerExt(slot int32) PlayerExt {
	return PlayerExt{
		Slot:              int(slot),
		ID:                e.id[slot],
		X:                 e.x[slot],
		Y:                 e.y[slot],
		Layer:             e.layer[slot],
		Hat:               e.hat[slot],
		Emote:             e.emote[slot],
		UnlockedLayerMask: e.unlocked[slot],
		Balance:           e.balance[slot],
		Caps:              e.caps[slot],
	}
}

// applyExt writes a PlayerExt back into the SoA state, repacking flags only
// when the hat or emote changed.
func (e *Engine) applyExt(slot int32, p *PlayerExt) {
	e.unlocked[slot] = p.UnlockedLayerMask
	e.caps[slot] = p.Caps
	if p.Hat&7 != e.hat[slot] || p.Emote&7 != e.emote[slot] {
		e.hat[slot], e.emote[slot] = p.Hat&7, p.Emote&7
		e.flags[slot] = protocol.PackFlags(e.layer[slot], e.hat[slot], e.emote[slot])
	}
}

// ---------------------------------------------------------------- input

func (e *Engine) onMessage(session uint32, op uint8, payload []byte) {
	slot, ok := e.slotOf.get(session)
	if !ok {
		return
	}
	if !e.joined[slot] {
		if op == protocol.OpHello {
			e.join(slot, payload)
		} else {
			// Anything before HELLO is a protocol error: drop it and forget it
			// here too, the transport reports no disconnect for a session it
			// was asked to drop.
			e.tx.DropSession(session)
			e.onDisconnect(session)
		}
		return
	}
	switch op {
	case protocol.OpHello:
		e.reject(slot, protocol.OpHello, rejectBadState)
	case protocol.OpMove:
		seq := binary.LittleEndian.Uint32(payload[0:])
		dx := math.Float32frombits(binary.LittleEndian.Uint32(payload[4:]))
		dy := math.Float32frombits(binary.LittleEndian.Uint32(payload[8:]))
		e.dx[slot], e.dy[slot] = unitDir(dx, dy)
		e.moveSeq[slot] = seq
	case protocol.OpUse:
		e.onUse(slot, binary.LittleEndian.Uint32(payload))
	case protocol.OpLayer:
		e.onLayer(slot, payload[4])
	default:
		if e.rules != nil && op >= protocol.ExtFirst {
			p := e.playerExt(slot)
			e.rules.HandleExtension(e.tickCtx(), &p, op, payload)
			e.applyExt(slot, &p)
		}
	}
}

func (e *Engine) onUse(slot int32, seq uint32) {
	if e.used[slot] && e.tick-e.lastUse[slot] < useCooldown {
		e.reject(slot, protocol.OpUse, rejectTooSoon)
		return
	}
	e.used[slot] = true
	e.lastUse[slot] = e.tick
	outcome, reward := rollUse(e.rng.Below(useTotalWeight))
	e.balance[slot] += reward
	e.rel[slot] = protocol.AppendUseResult(e.rel[slot], seq, outcome, e.balance[slot])
	if e.rules != nil {
		p := e.playerExt(slot)
		e.rules.OnUseReward(e.tickCtx(), &p, outcome, reward)
		e.applyExt(slot, &p)
	}
}

func (e *Engine) onLayer(slot int32, layer uint8) {
	if !e.m.Allows(e.x[slot], e.y[slot], layer) {
		e.reject(slot, protocol.OpLayer, rejectLayer)
		return
	}
	if !e.m.IsFree(layer) && e.unlocked[slot]&(1<<layer) == 0 {
		e.reject(slot, protocol.OpLayer, rejectLayerLocked)
		return
	}
	if layer == e.layer[slot] {
		return
	}
	e.layer[slot] = layer
	e.flags[slot] = protocol.PackFlags(layer, e.hat[slot], e.emote[slot])
}

func (e *Engine) reject(slot int32, op, reason uint8) {
	e.rel[slot] = protocol.AppendReject(e.rel[slot], op, reason)
}

// ---------------------------------------------------------------- simulation

func (e *Engine) move() {
	for _, s := range e.active {
		if e.dx[s] == 0 && e.dy[s] == 0 {
			continue
		}
		e.x[s], e.y[s] = e.m.Step(e.x[s], e.y[s], e.dx[s], e.dy[s], e.layer[s])
	}
}

func (e *Engine) jumpHotspot(period uint32) {
	for ; e.hotPeriod < period; e.hotPeriod++ {
		e.hotspot.Advance()
	}
	x, y := e.hotspot.At()
	for _, s := range e.active {
		e.rel[s] = protocol.AppendHotspot(e.rel[s], e.tick, x, y, hotspotRadius)
	}
}

// ---------------------------------------------------------------- extension host

// Send queues an extension frame for one joined player (ExtHost).
func (e *Engine) Send(slot int, frame []byte) {
	if slot < 0 || slot >= len(e.joined) || !e.joined[slot] {
		return
	}
	e.rel[slot] = append(e.rel[slot], frame...)
}

// Broadcast queues an extension frame for every joined player within radius of
// (x, y) (ExtHost). The frame is copied: the caller reuses its scratch.
func (e *Engine) Broadcast(x, y, radius float32, frame []byte) {
	off := len(e.bcastArena)
	e.bcastArena = append(e.bcastArena, frame...)
	e.bcasts = append(e.bcasts, pendingBroadcast{x: x, y: y, radius: radius, off: off, n: len(frame)})
}

// flushBroadcasts delivers this tick's queued broadcasts. It runs after the
// grid rebuild, so each one only visits the cells its radius can reach.
func (e *Engine) flushBroadcasts() {
	for i := range e.bcasts {
		b := &e.bcasts[i]
		e.broadcastNear(b.x, b.y, b.radius, e.bcastArena[b.off:b.off+b.n])
	}
	e.bcasts = e.bcasts[:0]
	e.bcastArena = e.bcastArena[:0]
}

// broadcastNear queues frame for every player within radius of (x, y), scanning
// the grid cells that overlap the radius box like fanPlayer does.
func (e *Engine) broadcastNear(x, y, radius float32, frame []byte) {
	r2 := radius * radius
	g := &e.grid
	rowLo := cellAxis(y - radius)
	rowHi := cellAxis(y + radius)
	for gy := rowLo; gy <= rowHi; gy++ {
		top := float32(gy) * terrain.CellSize
		bot := top + terrain.CellSize
		var ddy float32
		if y < top {
			ddy = top - y
		} else if y > bot {
			ddy = y - bot
		}
		if ddy > radius {
			continue
		}
		wdt := float32(math.Sqrt(float64(r2-ddy*ddy))) + 0.01
		x0 := cellAxis(x - wdt)
		x1 := cellAxis(x + wdt)
		row := gy * terrain.Grid
		a := g.start[row+x0]
		b := g.start[row+x1+1]
		slots := g.slot[a:b]
		pxs := g.px[a:b]
		pys := g.py[a:b]
		for k := range slots {
			ddx := pxs[k] - x
			dey := pys[k] - y
			if ddx*ddx+dey*dey <= r2 {
				s := int32(slots[k])
				e.rel[s] = append(e.rel[s], frame...)
			}
		}
	}
}

// BroadcastAll queues an extension frame for every joined player (ExtHost).
func (e *Engine) BroadcastAll(frame []byte) {
	for _, s := range e.active {
		e.rel[s] = append(e.rel[s], frame...)
	}
}

// rollUse maps a uniform draw in [0, 1000) to an outcome and its reward.
func rollUse(w uint32) (uint16, uint64) {
	var acc uint32
	for i, weight := range useWeights {
		acc += weight
		if w < acc {
			return uint16(i), useRewards[i]
		}
	}
	last := len(useWeights) - 1
	return uint16(last), useRewards[last]
}

// unitDir normalizes a MOVE direction exactly like core::unit_dir.
func unitDir(dx, dy float32) (float32, float32) {
	l := float32(math.Sqrt(float64(dx*dx + dy*dy)))
	if l > 1e-6 && !math.IsInf(float64(l), 0) && !math.IsNaN(float64(l)) {
		return dx / l, dy / l
	}
	return 0, 0
}

// cleanName keeps the HELLO name bytes the core allows and falls back to a
// generated name when nothing usable is left or it is longer than 16 bytes.
func cleanName(payload []byte, id uint32) string {
	var buf [16]byte
	n := 0
	if len(payload) > 0 {
		raw := payload[1:]
		if l := int(payload[0]); l < len(raw) {
			raw = raw[:l]
		}
		for _, c := range raw {
			if !isNameByte(c) {
				continue
			}
			if n < len(buf) {
				buf[n] = c
			}
			n++
		}
	}
	if n > len(buf) {
		return "raccoon" + strconv.FormatUint(uint64(id), 10)
	}
	for n > 0 && buf[n-1] == ' ' {
		n--
	}
	start := 0
	for start < n && buf[start] == ' ' {
		start++
	}
	if start == n {
		return "raccoon" + strconv.FormatUint(uint64(id), 10)
	}
	return string(buf[start:n])
}

func isNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == ' ' || c == '_' || c == '-' || c == '.'
}
