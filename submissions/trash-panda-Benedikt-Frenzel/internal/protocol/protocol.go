// Package protocol is the Trash Panda Tycoon wire codec.
//
// A game frame is little-endian: u16 length (the bytes after it), u8 opcode,
// then the payload. Opcodes below 0xA0 are the shared core contract and are
// validated strictly; 0xA0..0xFF are game extensions and stay opaque at the
// frame layer.
//
// Encoders append into caller-owned scratch (Append*), so a hot path can
// reuse one buffer and never allocate. Decoders slice the input instead of
// copying it.
package protocol

import (
	"encoding/binary"
	"errors"
	"math"
	"unicode/utf8"
)

// Core opcodes, client -> server.
const (
	OpHello uint8 = 0x01
	OpMove  uint8 = 0x02
	OpUse   uint8 = 0x03
	OpLayer uint8 = 0x04
)

// Core opcodes, server -> client.
const (
	OpWelcome uint8 = 0x81
	OpState   uint8 = 0x82
	OpLeave   uint8 = 0x83
	OpInfo    uint8 = 0x84
	OpResult  uint8 = 0x85
	OpHotspot uint8 = 0x86
	OpTickEnd uint8 = 0x87
	OpReject  uint8 = 0x88
)

// Extension opcodes. Both directions share 0xA0..0xFF; the names say which
// message each direction uses (SPEC.md §4.3).
const (
	ExtFirst uint8 = 0xA0

	ExtDumpsterStart  uint8 = 0xA1 // client -> server
	ExtDumpsterFinish uint8 = 0xA2 // client -> server
	ExtShopBuy        uint8 = 0xA3 // client -> server
	ExtSplatThrow     uint8 = 0xA4 // client -> server
	ExtEmote          uint8 = 0xA5 // client -> server
	ExtChat           uint8 = 0xA6 // client -> server

	ExtProfile     uint8 = 0xA1 // server -> client
	ExtDumpsterRes uint8 = 0xA2 // server -> client
	ExtSplatEvt    uint8 = 0xA4 // server -> client
	ExtChatEvt     uint8 = 0xA6 // server -> client
	ExtHeatmap     uint8 = 0xA7 // server -> client
)

// StateRecordSize is the wire size of one STATE record.
const StateRecordSize = 13

// Decode and validation errors. Callers treat ErrTruncated as "need more
// bytes" and everything else as malformed input.
var (
	ErrTruncated     = errors.New("protocol: truncated")
	ErrZeroLength    = errors.New("protocol: zero-length frame")
	ErrUnknownOpcode = errors.New("protocol: unknown core opcode")
	ErrBadPayload    = errors.New("protocol: bad payload")
	ErrBadKind       = errors.New("protocol: wrong datagram kind")
)

// Frame is one decoded game frame. Payload points into the decoded buffer.
type Frame struct {
	Opcode  uint8
	Payload []byte
}

// DecodeFrame decodes the first frame in buf and returns it with the number
// of bytes it used. Core opcodes (< 0xA0) are validated strictly: unknown
// opcodes, zero length, truncated payloads, trailing bytes and invalid
// lengths are errors. Extension opcodes (>= 0xA0) are returned opaque.
func DecodeFrame(buf []byte) (Frame, int, error) {
	if len(buf) < 2 {
		return Frame{}, 0, ErrTruncated
	}
	n := int(binary.LittleEndian.Uint16(buf))
	if n == 0 {
		return Frame{}, 0, ErrZeroLength
	}
	if len(buf) < 2+n {
		return Frame{}, 0, ErrTruncated
	}
	op := buf[2]
	payload := buf[3 : 2+n]
	if op < ExtFirst {
		if err := validateCore(op, payload); err != nil {
			return Frame{}, 0, err
		}
	}
	return Frame{Opcode: op, Payload: payload}, 2 + n, nil
}

// DecodeClientFrame decodes a frame a client may send: a core client opcode
// (HELLO..LAYER) or an extension. Server-only core opcodes are rejected.
func DecodeClientFrame(buf []byte) (Frame, int, error) {
	f, n, err := DecodeFrame(buf)
	if err != nil {
		return Frame{}, 0, err
	}
	if f.Opcode < ExtFirst && (f.Opcode < OpHello || f.Opcode > OpLayer) {
		return Frame{}, 0, ErrUnknownOpcode
	}
	return f, n, nil
}

// validateCore checks a core frame's payload against its fixed layout.
func validateCore(op uint8, p []byte) error {
	switch op {
	case OpHello:
		return validateStr(p)
	case OpMove:
		if len(p) != 12 || !finite32(p[4:8]) || !finite32(p[8:12]) {
			return ErrBadPayload
		}
	case OpUse:
		if len(p) != 4 {
			return ErrBadPayload
		}
	case OpLayer:
		if len(p) != 5 {
			return ErrBadPayload
		}
	case OpWelcome:
		if len(p) < 16 {
			return ErrBadPayload
		}
		return validateStr(p[16:])
	case OpState:
		if len(p) < 6 || len(p) != 6+StateRecordSize*int(binary.LittleEndian.Uint16(p[4:])) {
			return ErrBadPayload
		}
	case OpLeave:
		if len(p) < 6 || len(p) != 6+4*int(binary.LittleEndian.Uint16(p[4:])) {
			return ErrBadPayload
		}
	case OpInfo:
		if len(p) < 4 {
			return ErrBadPayload
		}
		return validateStr(p[4:])
	case OpResult:
		if len(p) != 14 {
			return ErrBadPayload
		}
	case OpHotspot:
		if len(p) != 16 {
			return ErrBadPayload
		}
	case OpTickEnd:
		if len(p) != 18 {
			return ErrBadPayload
		}
	case OpReject:
		if len(p) != 2 {
			return ErrBadPayload
		}
	default:
		return ErrUnknownOpcode
	}
	return nil
}

// validateStr checks one u8-length-prefixed UTF-8 string that must fill p.
func validateStr(p []byte) error {
	if len(p) < 1 {
		return ErrBadPayload
	}
	n := int(p[0])
	if len(p) != 1+n || !utf8.Valid(p[1:]) {
		return ErrBadPayload
	}
	return nil
}

func finite32(b []byte) bool {
	f := math.Float32frombits(binary.LittleEndian.Uint32(b))
	return !math.IsNaN(float64(f)) && !math.IsInf(float64(f), 0)
}

// PackFlags packs the 2-bit layer, 3-bit hat and 3-bit emote into the core
// flags byte (SPEC.md §4.1).
func PackFlags(layer, hat, emote uint8) uint8 {
	return layer&3 | (hat&7)<<2 | (emote&7)<<5
}

// UnpackFlags splits the core flags byte into layer, hat and emote.
func UnpackFlags(flags uint8) (layer, hat, emote uint8) {
	return flags & 3, flags >> 2 & 7, flags >> 5
}

// AppendFrame appends a whole frame with an already-built payload.
func AppendFrame(dst []byte, op uint8, payload []byte) []byte {
	dst, at := begin(dst, op)
	dst = append(dst, payload...)
	return end(dst, at)
}

// begin starts a frame and returns its offset for end.
func begin(dst []byte, op uint8) ([]byte, int) {
	at := len(dst)
	dst = append(dst, 0, 0, op)
	return dst, at
}

// end patches the length of the frame started at at.
func end(dst []byte, at int) []byte {
	n := len(dst) - at - 2
	if n > math.MaxUint16 {
		panic("protocol: frame too large")
	}
	binary.LittleEndian.PutUint16(dst[at:], uint16(n))
	return dst
}

func appendU16(dst []byte, v uint16) []byte {
	return binary.LittleEndian.AppendUint16(dst, v)
}

func appendU32(dst []byte, v uint32) []byte {
	return binary.LittleEndian.AppendUint32(dst, v)
}

func appendU64(dst []byte, v uint64) []byte {
	return binary.LittleEndian.AppendUint64(dst, v)
}

func appendF32(dst []byte, v float32) []byte {
	return appendU32(dst, math.Float32bits(v))
}

// appendStr writes the u8-length-prefixed string form of the wire format.
// Strings longer than 255 bytes are truncated on a UTF-8 rune boundary, the
// most the length byte holds.
func appendStr(dst []byte, s string) []byte {
	n := len(s)
	if n > 255 {
		n = 255
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
	}
	dst = append(dst, byte(n))
	return append(dst, s[:n]...)
}

// ---------------------------------------------------------------- core frames

// AppendHelloFrame appends a client HELLO frame.
func AppendHelloFrame(dst []byte, name string) []byte {
	dst, at := begin(dst, OpHello)
	dst = appendStr(dst, name)
	return end(dst, at)
}

// AppendMove appends a client MOVE frame.
func AppendMove(dst []byte, seq uint32, dx, dy float32) []byte {
	dst, at := begin(dst, OpMove)
	dst = appendU32(dst, seq)
	dst = appendF32(dst, dx)
	dst = appendF32(dst, dy)
	return end(dst, at)
}

// AppendUse appends a client USE frame.
func AppendUse(dst []byte, seq uint32) []byte {
	dst, at := begin(dst, OpUse)
	dst = appendU32(dst, seq)
	return end(dst, at)
}

// AppendLayer appends a client LAYER frame.
func AppendLayer(dst []byte, seq uint32, layer uint8) []byte {
	dst, at := begin(dst, OpLayer)
	dst = appendU32(dst, seq)
	dst = append(dst, layer)
	return end(dst, at)
}

// AppendWelcome appends a WELCOME frame.
func AppendWelcome(dst []byte, playerID, tick uint32, x, y float32, name string) []byte {
	dst, at := begin(dst, OpWelcome)
	dst = appendU32(dst, playerID)
	dst = appendU32(dst, tick)
	dst = appendF32(dst, x)
	dst = appendF32(dst, y)
	dst = appendStr(dst, name)
	return end(dst, at)
}

// AppendStateRecord appends one packed 13-byte STATE record.
func AppendStateRecord(dst []byte, id uint32, x, y float32, flags uint8) []byte {
	dst = appendU32(dst, id)
	dst = appendF32(dst, x)
	dst = appendF32(dst, y)
	return append(dst, flags)
}

// AppendState appends a STATE frame from packed 13-byte records. A trailing
// partial record is ignored. The caller keeps the frame within one datagram.
func AppendState(dst []byte, tick uint32, records []byte) []byte {
	n := len(records) / StateRecordSize
	records = records[:n*StateRecordSize]
	dst, at := begin(dst, OpState)
	dst = appendU32(dst, tick)
	dst = appendU16(dst, uint16(n))
	dst = append(dst, records...)
	return end(dst, at)
}

// AppendStateGrid appends a STATE frame gathering the 13-byte records at the
// given grid indexes, in order. dst grows at most once; the caller keeps the
// frame within one datagram. Consecutive indexes are copied as one run.
func AppendStateGrid(dst []byte, tick uint32, records []byte, idx []uint32) []byte {
	dst, at := begin(dst, OpState)
	dst = appendU32(dst, tick)
	dst = appendU16(dst, uint16(len(idx)))
	start := len(dst)
	need := len(idx) * StateRecordSize
	if cap(dst)-len(dst) < need {
		dst = append(dst, make([]byte, need)...)
	} else {
		dst = dst[:len(dst)+need]
	}
	p := start
	if len(idx) == 0 {
		return end(dst, at)
	}
	// A dense cell run is often the whole frame; copy it in one go.
	if last := idx[len(idx)-1]; last >= idx[0] && int(last-idx[0]) == len(idx)-1 {
		off := int(idx[0]) * StateRecordSize
		copy(dst[p:p+need], records[off:off+need])
		return end(dst, at)
	}
	for i := 0; i < len(idx); {
		first := idx[i]
		j := i + 1
		for j < len(idx) && idx[j] == idx[j-1]+1 {
			j++
		}
		off := int(first) * StateRecordSize
		n := (j - i) * StateRecordSize
		if n == StateRecordSize {
			copy(dst[p:p+StateRecordSize], records[off:off+StateRecordSize])
		} else {
			copy(dst[p:p+n], records[off:off+n])
		}
		p += n
		i = j
	}
	return end(dst, at)
}

// AppendLeave appends a LEAVE frame.
func AppendLeave(dst []byte, tick uint32, ids []uint32) []byte {
	dst, at := begin(dst, OpLeave)
	dst = appendU32(dst, tick)
	dst = appendU16(dst, uint16(len(ids)))
	for _, id := range ids {
		dst = appendU32(dst, id)
	}
	return end(dst, at)
}

// AppendInfo appends an INFO frame.
func AppendInfo(dst []byte, id uint32, name string) []byte {
	dst, at := begin(dst, OpInfo)
	dst = appendU32(dst, id)
	dst = appendStr(dst, name)
	return end(dst, at)
}

// AppendUseResult appends the RESULT frame answering a USE.
func AppendUseResult(dst []byte, seq uint32, outcome uint16, balance uint64) []byte {
	dst, at := begin(dst, OpResult)
	dst = appendU32(dst, seq)
	dst = appendU16(dst, outcome)
	dst = appendU64(dst, balance)
	return end(dst, at)
}

// AppendHotspot appends a HOTSPOT frame.
func AppendHotspot(dst []byte, tick uint32, x, y, radius float32) []byte {
	dst, at := begin(dst, OpHotspot)
	dst = appendU32(dst, tick)
	dst = appendF32(dst, x)
	dst = appendF32(dst, y)
	dst = appendF32(dst, radius)
	return end(dst, at)
}

// AppendTickEnd appends a TICK_END frame.
func AppendTickEnd(dst []byte, tick, lastMoveSeq uint32, x, y float32, flags, layer uint8) []byte {
	dst, at := begin(dst, OpTickEnd)
	dst = appendU32(dst, tick)
	dst = appendU32(dst, lastMoveSeq)
	dst = appendF32(dst, x)
	dst = appendF32(dst, y)
	dst = append(dst, flags, layer)
	return end(dst, at)
}

// AppendReject appends a REJECT frame.
func AppendReject(dst []byte, opcode, reason uint8) []byte {
	dst, at := begin(dst, OpReject)
	dst = append(dst, opcode, reason)
	return end(dst, at)
}

// --------------------------------------------------------- extension frames

// AppendDumpsterStart appends a DUMPSTER_START frame (0xA1, client -> server).
func AppendDumpsterStart(dst []byte, dumpsterID uint8) []byte {
	dst, at := begin(dst, ExtDumpsterStart)
	dst = append(dst, dumpsterID)
	return end(dst, at)
}

// AppendDumpsterFinish appends a DUMPSTER_FINISH frame (0xA2, client -> server).
func AppendDumpsterFinish(dst []byte, dumpsterID uint8, pressTicks []uint16) []byte {
	dst, at := begin(dst, ExtDumpsterFinish)
	dst = append(dst, dumpsterID)
	dst = appendU16(dst, uint16(len(pressTicks)))
	for _, t := range pressTicks {
		dst = appendU16(dst, t)
	}
	return end(dst, at)
}

// AppendShopBuy appends a SHOP_BUY frame (0xA3, client -> server).
func AppendShopBuy(dst []byte, itemType, itemID uint8) []byte {
	dst, at := begin(dst, ExtShopBuy)
	dst = append(dst, itemType, itemID)
	return end(dst, at)
}

// AppendSplatThrow appends a SPLAT_THROW frame (0xA4, client -> server).
func AppendSplatThrow(dst []byte, dx, dy int8, trashKind uint8) []byte {
	dst, at := begin(dst, ExtSplatThrow)
	dst = append(dst, byte(dx), byte(dy), trashKind)
	return end(dst, at)
}

// AppendEmote appends an EMOTE frame (0xA5, client -> server).
func AppendEmote(dst []byte, emoteKind uint8) []byte {
	dst, at := begin(dst, ExtEmote)
	dst = append(dst, emoteKind)
	return end(dst, at)
}

// AppendChat appends a CHAT frame (0xA6, client -> server).
func AppendChat(dst []byte, text string) []byte {
	dst, at := begin(dst, ExtChat)
	dst = appendStr(dst, text)
	return end(dst, at)
}

// AppendProfile appends a PROFILE frame (0xA1, server -> client).
func AppendProfile(dst []byte, caps uint64, unlockedLayerMask, ownedHatMask, equippedHat uint8) []byte {
	dst, at := begin(dst, ExtProfile)
	dst = appendU64(dst, caps)
	dst = append(dst, unlockedLayerMask, ownedHatMask, equippedHat)
	return end(dst, at)
}

// AppendDumpsterRes appends a DUMPSTER_RES frame (0xA2, server -> client).
func AppendDumpsterRes(dst []byte, kind, dumpsterID uint8, seedOrReward uint32, bonusHat uint8) []byte {
	dst, at := begin(dst, ExtDumpsterRes)
	dst = append(dst, kind, dumpsterID)
	dst = appendU32(dst, seedOrReward)
	dst = append(dst, bonusHat)
	return end(dst, at)
}

// AppendSplatEvt appends a SPLAT_EVT frame (0xA4, server -> client).
func AppendSplatEvt(dst []byte, fromID uint32, x, y float32, dx, dy int8, trashKind uint8) []byte {
	dst, at := begin(dst, ExtSplatEvt)
	dst = appendU32(dst, fromID)
	dst = appendF32(dst, x)
	dst = appendF32(dst, y)
	dst = append(dst, byte(dx), byte(dy), trashKind)
	return end(dst, at)
}

// AppendChatEvt appends a CHAT_EVT frame (0xA6, server -> client).
func AppendChatEvt(dst []byte, fromID uint32, text string) []byte {
	dst, at := begin(dst, ExtChatEvt)
	dst = appendU32(dst, fromID)
	dst = appendStr(dst, text)
	return end(dst, at)
}

// AppendHeatmap appends a HEATMAP frame (0xA7, server -> client).
func AppendHeatmap(dst []byte, tick uint32, density *[256]byte) []byte {
	dst, at := begin(dst, ExtHeatmap)
	dst = appendU32(dst, tick)
	dst = append(dst, density[:]...)
	return end(dst, at)
}
