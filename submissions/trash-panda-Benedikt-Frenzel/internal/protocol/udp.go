package protocol

import (
	"encoding/binary"
	"math"
)

// UDP datagram kinds (docs/PROTOCOL.md -> UDP transport).
const (
	KindHello     uint8 = 1
	KindChallenge uint8 = 2
	KindConnect   uint8 = 3
	KindAccept    uint8 = 4
	KindData      uint8 = 5
	KindBye       uint8 = 6
)

// Datagram sizes. The spec's wire names are DGRAM_MAX and REL_MAX.
const (
	// DGramMax is the largest datagram either side sends.
	DGramMax = 1400
	// RelMax is the largest reliable message body (whole frames only).
	RelMax = 1300
	// HelloMin is the minimum zero-padded size of a HELLO datagram.
	HelloMin = 32
	// DataHdr is the fixed DATA header size: kind, session, ack, tick,
	// rel_next, seg, nseg, nrel.
	DataHdr = 21
	// NsegAt is the offset of the nseg byte in a DATA header.
	NsegAt = 18
	// RelHdr is the size of one reliable message header: seq, len.
	RelHdr = 6
)

// AppendHello appends a HELLO datagram: kind, nonce, then zero padding to
// HelloMin bytes.
func AppendHello(dst []byte, nonce uint64) []byte {
	dst = append(dst, KindHello)
	dst = appendU64(dst, nonce)
	var pad [HelloMin - 9]byte
	return append(dst, pad[:]...)
}

// DecodeHello decodes a HELLO datagram's nonce.
func DecodeHello(buf []byte) (nonce uint64, err error) {
	if len(buf) < 1 {
		return 0, ErrTruncated
	}
	if buf[0] != KindHello {
		return 0, ErrBadKind
	}
	if len(buf) < HelloMin {
		return 0, ErrTruncated
	}
	return binary.LittleEndian.Uint64(buf[1:]), nil
}

// AppendChallenge appends a CHALLENGE datagram.
func AppendChallenge(dst []byte, nonce, cookie uint64) []byte {
	dst = append(dst, KindChallenge)
	dst = appendU64(dst, nonce)
	return appendU64(dst, cookie)
}

// AppendConnect appends a CONNECT datagram.
func AppendConnect(dst []byte, nonce, cookie uint64) []byte {
	dst = append(dst, KindConnect)
	dst = appendU64(dst, nonce)
	return appendU64(dst, cookie)
}

// AppendAccept appends an ACCEPT datagram.
func AppendAccept(dst []byte, nonce uint64, session uint32) []byte {
	dst = append(dst, KindAccept)
	dst = appendU64(dst, nonce)
	return appendU32(dst, session)
}

// AppendBye appends a BYE datagram.
func AppendBye(dst []byte, session uint32) []byte {
	dst = append(dst, KindBye)
	return appendU32(dst, session)
}

// DecodeChallenge decodes a CHALLENGE datagram.
func DecodeChallenge(buf []byte) (nonce, cookie uint64, err error) {
	return decodePair(buf, KindChallenge)
}

// DecodeConnect decodes a CONNECT datagram.
func DecodeConnect(buf []byte) (nonce, cookie uint64, err error) {
	return decodePair(buf, KindConnect)
}

func decodePair(buf []byte, kind uint8) (uint64, uint64, error) {
	if len(buf) < 1 {
		return 0, 0, ErrTruncated
	}
	if buf[0] != kind {
		return 0, 0, ErrBadKind
	}
	if len(buf) < 17 {
		return 0, 0, ErrTruncated
	}
	return binary.LittleEndian.Uint64(buf[1:]), binary.LittleEndian.Uint64(buf[9:]), nil
}

// DecodeAccept decodes an ACCEPT datagram.
func DecodeAccept(buf []byte) (nonce uint64, session uint32, err error) {
	if len(buf) < 1 {
		return 0, 0, ErrTruncated
	}
	if buf[0] != KindAccept {
		return 0, 0, ErrBadKind
	}
	if len(buf) < 13 {
		return 0, 0, ErrTruncated
	}
	return binary.LittleEndian.Uint64(buf[1:]), binary.LittleEndian.Uint32(buf[9:]), nil
}

// DecodeBye decodes a BYE datagram.
func DecodeBye(buf []byte) (session uint32, err error) {
	if len(buf) < 1 {
		return 0, ErrTruncated
	}
	if buf[0] != KindBye {
		return 0, ErrBadKind
	}
	if len(buf) < 5 {
		return 0, ErrTruncated
	}
	return binary.LittleEndian.Uint32(buf[1:]), nil
}

// AppendDataHeader appends the fixed DATA header and returns the offset of the
// nrel field for SetNRel. Reliable messages and the unreliable tail follow.
func AppendDataHeader(dst []byte, session, ack, tick, relNext uint32, seg, nseg uint8) ([]byte, int) {
	dst = append(dst, KindData)
	dst = appendU32(dst, session)
	dst = appendU32(dst, ack)
	dst = appendU32(dst, tick)
	dst = appendU32(dst, relNext)
	dst = append(dst, seg, nseg)
	at := len(dst)
	dst = append(dst, 0, 0)
	return dst, at
}

// SetNRel patches the reliable-message count written by AppendDataHeader.
func SetNRel(dst []byte, at int, n uint16) {
	binary.LittleEndian.PutUint16(dst[at:], n)
}

// AppendRel appends one reliable message (seq, len, whole frames).
func AppendRel(dst []byte, seq uint32, body []byte) []byte {
	if len(body) > math.MaxUint16 {
		panic("protocol: reliable message too large")
	}
	dst = appendU32(dst, seq)
	dst = appendU16(dst, uint16(len(body)))
	return append(dst, body...)
}

// Rel is one reliable message inside a DATA datagram, pointing into it.
type Rel struct {
	Seq  uint32
	Body []byte
}

// Data is a decoded DATA datagram. Rel is filled from the caller's scratch;
// Unrel points into buf and stops before any zero padding.
type Data struct {
	Session uint32
	Ack     uint32
	Tick    uint32
	RelNext uint32
	Seg     uint8
	NSeg    uint8
	Rel     []Rel
	Unrel   []byte
}

// DecodeData decodes a DATA datagram. Reliable message bodies reuse scratch
// when it has the capacity, so a transport can decode without allocating.
func DecodeData(buf []byte, scratch []Rel) (Data, error) {
	if len(buf) < 1 {
		return Data{}, ErrTruncated
	}
	if buf[0] != KindData {
		return Data{}, ErrBadKind
	}
	if len(buf) < DataHdr {
		return Data{}, ErrTruncated
	}
	d := Data{
		Session: binary.LittleEndian.Uint32(buf[1:]),
		Ack:     binary.LittleEndian.Uint32(buf[5:]),
		Tick:    binary.LittleEndian.Uint32(buf[9:]),
		RelNext: binary.LittleEndian.Uint32(buf[13:]),
		Seg:     buf[17],
		NSeg:    buf[18],
	}
	nrel := int(binary.LittleEndian.Uint16(buf[19:]))
	p := DataHdr
	if nrel*RelHdr > len(buf)-p {
		return Data{}, ErrTruncated
	}
	rel := scratch[:0]
	for i := 0; i < nrel; i++ {
		if len(buf) < p+RelHdr {
			return Data{}, ErrTruncated
		}
		seq := binary.LittleEndian.Uint32(buf[p:])
		n := int(binary.LittleEndian.Uint16(buf[p+4:]))
		p += RelHdr
		if len(buf) < p+n {
			return Data{}, ErrTruncated
		}
		rel = append(rel, Rel{Seq: seq, Body: buf[p : p+n]})
		p += n
	}
	// The unreliable tail runs to the end, or stops at zero padding.
	e := p
	for e+2 <= len(buf) {
		n := int(binary.LittleEndian.Uint16(buf[e:]))
		if n == 0 || e+2+n > len(buf) {
			break
		}
		e += 2 + n
	}
	d.Rel = rel
	d.Unrel = buf[p:e]
	return d, nil
}

// SplitFrames splits a run of whole frames into chunks of at most RelMax
// bytes, cut at frame boundaries. A single larger frame gets a chunk of its
// own. emit is called with slices of buf, so nothing is copied.
func SplitFrames(buf []byte, emit func([]byte)) {
	start, p := 0, 0
	for p+2 <= len(buf) {
		n := 2 + int(binary.LittleEndian.Uint16(buf[p:]))
		if p+n > len(buf) {
			break
		}
		if p+n-start > RelMax && p > start {
			emit(buf[start:p])
			start = p
		}
		p += n
	}
	if p > start {
		emit(buf[start:p])
	}
}

// IsUnreliableOp reports whether opcode travels on the unreliable lane.
func IsUnreliableOp(op uint8) bool {
	return op == OpState || op == OpTickEnd
}
