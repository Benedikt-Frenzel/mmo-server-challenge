package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"testing"
)

func unhex(tb testing.TB, s string) []byte {
	tb.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		tb.Fatalf("bad hex fixture: %v", err)
	}
	return b
}

// Golden fixtures are hand-written wire bytes, independent of the encoders.
const (
	helloHex   = "05000103626f62"
	moveHex    = "0d0002010000000000803f000000bf"
	useHex     = "05000307000000"
	layerHex   = "0600040900000002"
	welcomeHex = "1900812a000000640000000000c03f0000204007726163636f6f6e"
	stateHex   = "210082050000000200010000000000003f0000c03f0502000000000080bf00000000ff"
	leaveHex   = "0f00830600000002000a00000014000000"
	infoHex    = "110084070000000b54726173682050616e6461"
	resultHex  = "0f008503000000040015cd5b0700000000"
	hotspotHex = "110086b004000000409c4500481c4500004843"
	tickEndHex = "1300874d0000000c0000000080c84200804843a502"
	rejectHex  = "030088030f"

	dumpsterStartHex  = "0200a105"
	dumpsterFinishHex = "0a00a20503000a0014001e00"
	shopBuyHex        = "0300a30107"
	splatThrowHex     = "0400a4ff0201"
	emoteHex          = "0200a503"
	chatHex           = "0400a6026869"
	profileHex        = "0c00a1e8030000000000000f5502"
	dumpsterResHex    = "0800a20105fa00000003"
	splatEvtHex       = "1000a42a0000000000c03f00002040ff0201"
	chatEvtHex        = "0800a62a000000026869"

	helloDgramHex     = "0108070605040302010000000000000000000000000000000000000000000000"
	challengeDgramHex = "0208070605040302011817161514131211"
	connectDgramHex   = "0308070605040302011817161514131211"
	acceptDgramHex    = "04080706050403020104030201"
	byeDgramHex       = "0604030201"
	dataDgramHex      = "050500000002000000070000000300000000010100030000000500030088030f1300874d0000000c0000000080c84200804843a5020000"
)

func TestCoreFramesGolden(t *testing.T) {
	cases := []struct {
		name string
		op   uint8
		raw  string
		enc  func([]byte) []byte
	}{
		{"HELLO", OpHello, helloHex, func(b []byte) []byte { return AppendHelloFrame(b, "bob") }},
		{"MOVE", OpMove, moveHex, func(b []byte) []byte { return AppendMove(b, 1, 1.0, -0.5) }},
		{"USE", OpUse, useHex, func(b []byte) []byte { return AppendUse(b, 7) }},
		{"LAYER", OpLayer, layerHex, func(b []byte) []byte { return AppendLayer(b, 9, 2) }},
		{"WELCOME", OpWelcome, welcomeHex, func(b []byte) []byte {
			return AppendWelcome(b, 42, 100, 1.5, 2.5, "raccoon")
		}},
		{"STATE", OpState, stateHex, func(b []byte) []byte {
			var recs []byte
			recs = AppendStateRecord(recs, 1, 0.5, 1.5, 5)
			recs = AppendStateRecord(recs, 2, -1.0, 0.0, 0xff)
			return AppendState(b, 5, recs)
		}},
		{"LEAVE", OpLeave, leaveHex, func(b []byte) []byte { return AppendLeave(b, 6, []uint32{10, 20}) }},
		{"INFO", OpInfo, infoHex, func(b []byte) []byte { return AppendInfo(b, 7, "Trash Panda") }},
		{"RESULT", OpResult, resultHex, func(b []byte) []byte { return AppendUseResult(b, 3, 4, 123456789) }},
		{"HOTSPOT", OpHotspot, hotspotHex, func(b []byte) []byte { return AppendHotspot(b, 1200, 5000, 2500.5, 200) }},
		{"TICK_END", OpTickEnd, tickEndHex, func(b []byte) []byte {
			return AppendTickEnd(b, 77, 12, 100.25, 200.5, 0xA5, 2)
		}},
		{"REJECT", OpReject, rejectHex, func(b []byte) []byte { return AppendReject(b, 0x03, 15) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := unhex(t, c.raw)
			f, n, err := DecodeFrame(raw)
			if err != nil {
				t.Fatalf("DecodeFrame: %v", err)
			}
			if f.Opcode != c.op {
				t.Fatalf("opcode = %#x, want %#x", f.Opcode, c.op)
			}
			if n != len(raw) {
				t.Fatalf("consumed %d, want %d", n, len(raw))
			}
			if !bytes.Equal(f.Payload, raw[3:]) {
				t.Fatalf("payload = %x, want %x", f.Payload, raw[3:])
			}
			if got := c.enc(make([]byte, 0, 64)); !bytes.Equal(got, raw) {
				t.Fatalf("encoded = %x, want %x", got, raw)
			}
		})
	}
}

func TestDecodeClientCore(t *testing.T) {
	raw := unhex(t, helloHex)
	f, _, err := DecodeFrame(raw)
	if err != nil {
		t.Fatal(err)
	}
	if n := int(f.Payload[0]); string(f.Payload[1:1+n]) != "bob" {
		t.Fatalf("HELLO name = %q", f.Payload[1:1+n])
	}

	raw = unhex(t, moveHex)
	f, _, err = DecodeFrame(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := f.Payload
	if seq := binary.LittleEndian.Uint32(p); seq != 1 {
		t.Fatalf("MOVE seq = %d", seq)
	}
	if dx := math.Float32frombits(binary.LittleEndian.Uint32(p[4:])); dx != 1.0 {
		t.Fatalf("MOVE dx = %v", dx)
	}
	if dy := math.Float32frombits(binary.LittleEndian.Uint32(p[8:])); dy != -0.5 {
		t.Fatalf("MOVE dy = %v", dy)
	}

	raw = unhex(t, useHex)
	f, _, err = DecodeFrame(raw)
	if err != nil {
		t.Fatal(err)
	}
	if seq := binary.LittleEndian.Uint32(f.Payload); seq != 7 {
		t.Fatalf("USE seq = %d", seq)
	}

	raw = unhex(t, layerHex)
	f, _, err = DecodeFrame(raw)
	if err != nil {
		t.Fatal(err)
	}
	if seq, layer := binary.LittleEndian.Uint32(f.Payload), f.Payload[4]; seq != 9 || layer != 2 {
		t.Fatalf("LAYER = %d, %d", seq, layer)
	}
}

func TestExtensionFramesGolden(t *testing.T) {
	var density [256]byte
	for i := range density {
		density[i] = 0xAB
	}
	cases := []struct {
		name string
		raw  string
		enc  func([]byte) []byte
	}{
		{"DUMPSTER_START", dumpsterStartHex, func(b []byte) []byte { return AppendDumpsterStart(b, 5) }},
		{"DUMPSTER_FINISH", dumpsterFinishHex, func(b []byte) []byte {
			return AppendDumpsterFinish(b, 5, []uint16{10, 20, 30})
		}},
		{"SHOP_BUY", shopBuyHex, func(b []byte) []byte { return AppendShopBuy(b, 1, 7) }},
		{"SPLAT_THROW", splatThrowHex, func(b []byte) []byte { return AppendSplatThrow(b, -1, 2, 1) }},
		{"EMOTE", emoteHex, func(b []byte) []byte { return AppendEmote(b, 3) }},
		{"CHAT", chatHex, func(b []byte) []byte { return AppendChat(b, "hi") }},
		{"PROFILE", profileHex, func(b []byte) []byte { return AppendProfile(b, 1000, 0x0f, 0x55, 2) }},
		{"DUMPSTER_RES", dumpsterResHex, func(b []byte) []byte { return AppendDumpsterRes(b, 1, 5, 250, 3) }},
		{"SPLAT_EVT", splatEvtHex, func(b []byte) []byte { return AppendSplatEvt(b, 42, 1.5, 2.5, -1, 2, 1) }},
		{"CHAT_EVT", chatEvtHex, func(b []byte) []byte { return AppendChatEvt(b, 42, "hi") }},
		{"HEATMAP", "0501a764000000" + strings.Repeat("ab", 256), func(b []byte) []byte {
			return AppendHeatmap(b, 100, &density)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := unhex(t, c.raw)
			f, n, err := DecodeFrame(raw)
			if err != nil {
				t.Fatalf("DecodeFrame: %v", err)
			}
			if f.Opcode < ExtFirst {
				t.Fatalf("extension opcode %#x decoded as core", f.Opcode)
			}
			if n != len(raw) {
				t.Fatalf("consumed %d, want %d", n, len(raw))
			}
			if got := c.enc(make([]byte, 0, len(raw))); !bytes.Equal(got, raw) {
				t.Fatalf("encoded = %x, want %x", got, raw)
			}
		})
	}
}

func TestExtensionRangeIsOpaque(t *testing.T) {
	for i := int(ExtFirst); i <= 0xFF; i++ {
		raw := []byte{2, 0, byte(i), 0xAB}
		f, n, err := DecodeFrame(raw)
		if err != nil {
			t.Fatalf("opcode %#x: %v", i, err)
		}
		if f.Opcode != byte(i) || n != len(raw) || !bytes.Equal(f.Payload, []byte{0xAB}) {
			t.Fatalf("opcode %#x: got %+v, %d", i, f, n)
		}
	}
}

func TestFrameStream(t *testing.T) {
	var buf []byte
	buf = AppendHelloFrame(buf, "bob")
	buf = AppendUse(buf, 7)
	buf = AppendEmote(buf, 3)
	want := []uint8{OpHello, OpUse, ExtEmote}
	for i, op := range want {
		f, n, err := DecodeFrame(buf)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if f.Opcode != op {
			t.Fatalf("frame %d opcode = %#x, want %#x", i, f.Opcode, op)
		}
		buf = buf[n:]
	}
	if len(buf) != 0 {
		t.Fatalf("%d trailing bytes", len(buf))
	}
}

func TestAppendStateGridGathersIndexes(t *testing.T) {
	var recs []byte
	for i := uint32(0); i < 6; i++ {
		recs = AppendStateRecord(recs, i+100, float32(i), float32(i)+0.5, uint8(i))
	}
	for _, idx := range [][]uint32{
		{0, 1, 2, 3, 4, 5}, // one contiguous run
		{1, 3, 4, 5},       // gap
		{5, 0, 2},          // unsorted still gathered in order
		{0, 2, 1, 3},       // must not be reordered by a contiguous check
	} {
		var want []byte
		for _, k := range idx {
			want = append(want, recs[int(k)*StateRecordSize:int(k+1)*StateRecordSize]...)
		}
		got := AppendStateGrid(nil, 9, recs, idx)
		if !bytes.Equal(got, AppendState(nil, 9, want)) {
			t.Fatalf("idx %v: got %x", idx, got)
		}
	}
}

// TestAppendStateGridPreSized checks that a destination with room for the whole
// frame is never reallocated, while a nil or small one grows to the same bytes.
func TestAppendStateGridPreSized(t *testing.T) {
	recs := make([]byte, 200*StateRecordSize)
	for i := range recs {
		recs[i] = byte(i)
	}
	idx := make([]uint32, 200)
	for i := range idx {
		idx[i] = uint32(i)
	}

	buf := make([]byte, 0, len(recs)+32)
	base := &buf[:1][0]
	got := AppendStateGrid(buf, 3, recs, idx)
	if &got[0] != base {
		t.Fatal("pre-sized destination was reallocated")
	}
	if want := AppendStateGrid(nil, 3, recs, idx); !bytes.Equal(got, want) {
		t.Fatal("pre-sized and grown destinations differ")
	}
	if want := AppendStateGrid(make([]byte, 0, 8), 3, recs, idx); !bytes.Equal(got, want) {
		t.Fatal("small destination grew to different bytes")
	}
	if n := testing.AllocsPerRun(100, func() {
		_ = AppendStateGrid(buf, 3, recs, idx)
	}); n != 0 {
		t.Fatalf("pre-sized AppendStateGrid allocates %v times", n)
	}
}

func TestDecodeClientFrame(t *testing.T) {
	accepted := [][]byte{
		AppendHelloFrame(nil, "bob"),
		AppendMove(nil, 1, 0, 0),
		AppendUse(nil, 1),
		AppendLayer(nil, 1, 0),
		AppendEmote(nil, 3),
	}
	for _, raw := range accepted {
		if _, n, err := DecodeClientFrame(raw); err != nil || n != len(raw) {
			t.Fatalf("client frame %x: %d, %v", raw, n, err)
		}
	}
	server := [][]byte{
		AppendWelcome(nil, 1, 2, 3, 4, "x"),
		AppendState(nil, 1, nil),
		AppendLeave(nil, 1, nil),
		AppendInfo(nil, 1, "x"),
		AppendUseResult(nil, 1, 2, 3),
		AppendHotspot(nil, 1, 2, 3, 4),
		AppendTickEnd(nil, 1, 2, 3, 4, 5, 6),
		AppendReject(nil, 3, 15),
	}
	for _, raw := range server {
		if _, _, err := DecodeClientFrame(raw); !errors.Is(err, ErrUnknownOpcode) {
			t.Fatalf("server frame %x: err = %v, want %v", raw, err, ErrUnknownOpcode)
		}
	}
}

func TestMalformedFrames(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want error
	}{
		{"unknown core opcode", "010005", ErrUnknownOpcode},
		{"zero length", "0000", ErrZeroLength},
		{"short header", "01", ErrTruncated},
		{"truncated payload", "0500010362", ErrTruncated},
		{"move trailing byte", "0e0002000000000000803f000000bf00", ErrBadPayload},
		{"move short", "0c0002000000000000803f000000", ErrBadPayload},
		{"move nan", "0d0002010000000000c07f00000000", ErrBadPayload},
		{"move inf", "0d000201000000000000000000807f", ErrBadPayload},
		{"hello bad str len", "04000103626f", ErrBadPayload},
		{"hello invalid utf8", "04000102c328", ErrBadPayload},
		{"use extra", "0600030700000000", ErrBadPayload},
		{"layer short", "05000409000000", ErrBadPayload},
		{"welcome short", "1000812a000000640000000000c03f000000", ErrBadPayload},
		{"welcome trailing", "1400812a000000640000000000c03f00002040016100", ErrBadPayload},
		{"info missing name", "05008407000000", ErrBadPayload},
		{"state count overrun", "130082050000000100000000000000000000000000", ErrBadPayload},
		{"state trailing", "08008205000000000000", ErrBadPayload},
		{"leave count overrun", "0b00830600000002000a000000", ErrBadPayload},
		{"result short", "0e008503000000040000000000000000", ErrBadPayload},
		{"hotspot short", "100086b004000000409c4500481c45000000", ErrBadPayload},
		{"tick_end extra", "1400874d0000000c0000000080c84200804843a50200", ErrBadPayload},
		{"reject extra", "040088030f00", ErrBadPayload},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := unhex(t, c.raw)
			_, n, err := DecodeFrame(raw)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if n != 0 {
				t.Fatalf("consumed %d on error", n)
			}
		})
	}
}

func TestOversizedString(t *testing.T) {
	// str len 255 with only 254 bytes present
	raw := []byte{0, 0, OpHello, 255}
	raw = append(raw, make([]byte, 254)...)
	binary.LittleEndian.PutUint16(raw, uint16(len(raw)-2))
	if _, _, err := DecodeFrame(raw); !errors.Is(err, ErrBadPayload) {
		t.Fatalf("err = %v, want %v", err, ErrBadPayload)
	}
	// and the same string complete is a valid frame (the game may still reject
	// the name, but the wire layout is fine)
	raw = append(raw, 0)
	binary.LittleEndian.PutUint16(raw, uint16(len(raw)-2))
	if _, _, err := DecodeFrame(raw); err != nil {
		t.Fatalf("complete 255-byte name: %v", err)
	}
}

func TestAppendStrUTF8Truncation(t *testing.T) {
	s := strings.Repeat("a", 254) + "é" // 256 bytes, the last rune straddles 255
	raw := AppendWelcome(nil, 1, 2, 3, 4, s)
	f, _, err := DecodeFrame(raw)
	if err != nil {
		t.Fatalf("DecodeFrame: %v", err)
	}
	p := f.Payload[16:]
	if n := int(p[0]); n != 254 || string(p[1:1+n]) != strings.Repeat("a", 254) {
		t.Fatalf("name = %d bytes %q", n, p[1:])
	}
}

func TestFlags(t *testing.T) {
	cases := []struct {
		layer, hat, emote uint8
		want              uint8
	}{
		{0, 0, 0, 0x00},
		{1, 0, 0, 0x01},
		{2, 1, 0, 0x06},
		{3, 7, 5, 0xBF},
		{3, 7, 7, 0xFF},
	}
	for _, c := range cases {
		got := PackFlags(c.layer, c.hat, c.emote)
		if got != c.want {
			t.Fatalf("PackFlags(%d, %d, %d) = %#x, want %#x", c.layer, c.hat, c.emote, got, c.want)
		}
		layer, hat, emote := UnpackFlags(got)
		if layer != c.layer || hat != c.hat || emote != c.emote {
			t.Fatalf("UnpackFlags(%#x) = %d, %d, %d", got, layer, hat, emote)
		}
	}
	for f := 0; f <= 0xFF; f++ {
		if got := PackFlags(UnpackFlags(uint8(f))); got != uint8(f) {
			t.Fatalf("flags %#x round-trips to %#x", f, got)
		}
	}
}

func TestUDPGolden(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		enc  func([]byte) []byte
	}{
		{"HELLO", helloDgramHex, func(b []byte) []byte { return AppendHello(b, 0x0102030405060708) }},
		{"CHALLENGE", challengeDgramHex, func(b []byte) []byte {
			return AppendChallenge(b, 0x0102030405060708, 0x1112131415161718)
		}},
		{"CONNECT", connectDgramHex, func(b []byte) []byte {
			return AppendConnect(b, 0x0102030405060708, 0x1112131415161718)
		}},
		{"ACCEPT", acceptDgramHex, func(b []byte) []byte { return AppendAccept(b, 0x0102030405060708, 0x01020304) }},
		{"BYE", byeDgramHex, func(b []byte) []byte { return AppendBye(b, 0x01020304) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := unhex(t, c.raw)
			if got := c.enc(make([]byte, 0, 64)); !bytes.Equal(got, raw) {
				t.Fatalf("encoded = %x, want %x", got, raw)
			}
		})
	}
}

func TestUDPDecode(t *testing.T) {
	const nonce, cookie = 0x0102030405060708, 0x1112131415161718
	if n, err := DecodeHello(AppendHello(nil, nonce)); err != nil || n != nonce {
		t.Fatalf("HELLO = %#x, %v", n, err)
	}
	if n, c, err := DecodeChallenge(AppendChallenge(nil, nonce, cookie)); err != nil || n != nonce || c != cookie {
		t.Fatalf("CHALLENGE = %#x, %#x, %v", n, c, err)
	}
	if n, c, err := DecodeConnect(AppendConnect(nil, nonce, cookie)); err != nil || n != nonce || c != cookie {
		t.Fatalf("CONNECT = %#x, %#x, %v", n, c, err)
	}
	if n, s, err := DecodeAccept(AppendAccept(nil, nonce, 0x01020304)); err != nil || n != nonce || s != 0x01020304 {
		t.Fatalf("ACCEPT = %#x, %#x, %v", n, s, err)
	}
	if s, err := DecodeBye(AppendBye(nil, 0x01020304)); err != nil || s != 0x01020304 {
		t.Fatalf("BYE = %#x, %v", s, err)
	}
}

func TestHelloPadding(t *testing.T) {
	d := AppendHello(nil, 7)
	if len(d) != HelloMin {
		t.Fatalf("HELLO is %d bytes, want %d", len(d), HelloMin)
	}
	if binary.LittleEndian.Uint64(d[1:]) != 7 {
		t.Fatalf("nonce = %d", binary.LittleEndian.Uint64(d[1:]))
	}
	if !bytes.Equal(d[9:], make([]byte, HelloMin-9)) {
		t.Fatalf("padding = %x", d[9:])
	}
}

func TestDataGolden(t *testing.T) {
	raw := unhex(t, dataDgramHex)
	scratch := make([]Rel, 0, 1)
	d, err := DecodeData(raw, scratch)
	if err != nil {
		t.Fatal(err)
	}
	if d.Session != 5 || d.Ack != 2 || d.Tick != 7 || d.RelNext != 3 || d.Seg != 0 || d.NSeg != 1 {
		t.Fatalf("header = %+v", d)
	}
	if len(d.Rel) != 1 || d.Rel[0].Seq != 3 {
		t.Fatalf("rel = %+v", d.Rel)
	}
	reject := unhex(t, rejectHex)
	if !bytes.Equal(d.Rel[0].Body, reject) {
		t.Fatalf("rel body = %x", d.Rel[0].Body)
	}
	tickEnd := unhex(t, tickEndHex)
	if !bytes.Equal(d.Unrel, tickEnd) {
		t.Fatalf("unrel = %x, want %x", d.Unrel, tickEnd)
	}

	// Build the same datagram with the primitives (zero padding included).
	got, at := AppendDataHeader(make([]byte, 0, DGramMax), 5, 2, 7, 3, 0, 1)
	got = AppendRel(got, 3, reject)
	SetNRel(got, at, 1)
	got = append(got, tickEnd...)
	got = append(got, 0, 0)
	if !bytes.Equal(got, raw) {
		t.Fatalf("built = %x, want %x", got, raw)
	}
}

func TestDataDecodeReusesScratch(t *testing.T) {
	raw := unhex(t, dataDgramHex)
	scratch := make([]Rel, 0, 4)
	first, err := DecodeData(raw, scratch)
	if err != nil {
		t.Fatal(err)
	}
	second, err := DecodeData(raw, first.Rel)
	if err != nil {
		t.Fatal(err)
	}
	if &second.Rel[0] != &first.Rel[0] {
		t.Fatal("Rel was not written into the caller's scratch")
	}
}

func TestDecodeDataForgedNRel(t *testing.T) {
	d, at := AppendDataHeader(nil, 1, 1, 1, 1, 0, 1)
	SetNRel(d, at, 65535)
	d = append(d, make([]byte, DGramMax-len(d))...)
	var err error
	if got := testing.AllocsPerRun(100, func() {
		sinkData, err = DecodeData(d, nil)
	}); got != 0 {
		t.Fatalf("DecodeData: %v allocs/op", got)
	}
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("err = %v, want %v", err, ErrTruncated)
	}
}

func TestMalformedDatagrams(t *testing.T) {
	cases := []struct {
		name string
		dec  func() error
		want error
	}{
		{"empty hello", func() error { _, err := DecodeHello(nil); return err }, ErrTruncated},
		{"short hello", func() error { _, err := DecodeHello([]byte{KindHello, 1, 2}); return err }, ErrTruncated},
		{"hello wrong kind", func() error { _, err := DecodeHello([]byte{KindBye}); return err }, ErrBadKind},
		{"short challenge", func() error { _, _, err := DecodeChallenge([]byte{KindChallenge, 1}); return err }, ErrTruncated},
		{"connect wrong kind", func() error {
			_, _, err := DecodeConnect(make([]byte, 17))
			return err
		}, ErrBadKind},
		{"short accept", func() error { _, _, err := DecodeAccept([]byte{KindAccept}); return err }, ErrTruncated},
		{"short bye", func() error { _, err := DecodeBye([]byte{KindBye}); return err }, ErrTruncated},
		{"empty data", func() error { _, err := DecodeData(nil, nil); return err }, ErrTruncated},
		{"short data", func() error {
			_, err := DecodeData([]byte{KindData, 1, 2, 3}, nil)
			return err
		}, ErrTruncated},
		{"data wrong kind", func() error { _, err := DecodeData([]byte{KindBye}, nil); return err }, ErrBadKind},
		{"nrel overrun", func() error {
			d, _ := AppendDataHeader(nil, 1, 1, 1, 1, 0, 1)
			SetNRel(d, 19, 1)
			_, err := DecodeData(d, nil)
			return err
		}, ErrTruncated},
		{"rel body overrun", func() error {
			d, at := AppendDataHeader(nil, 1, 1, 1, 1, 0, 1)
			d = AppendRel(d, 1, []byte{1, 2, 3, 4})
			SetNRel(d, at, 1)
			_, err := DecodeData(d[:len(d)-1], nil)
			return err
		}, ErrTruncated},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := c.dec(); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
}

func TestSplitFrames(t *testing.T) {
	var buf []byte
	for i := 0; i < 40; i++ {
		buf = AppendFrame(buf, ExtShopBuy, bytes.Repeat([]byte{7}, 50+i))
	}
	var total, chunks int
	SplitFrames(buf, func(c []byte) {
		chunks++
		if len(c) > RelMax {
			t.Fatalf("chunk of %d bytes", len(c))
		}
		used := 0
		for used < len(c) {
			_, n, err := DecodeFrame(c[used:])
			if err != nil {
				t.Fatalf("chunk frame: %v", err)
			}
			used += n
		}
		total += len(c)
	})
	if total != len(buf) || chunks < 2 {
		t.Fatalf("total %d/%d in %d chunks", total, len(buf), chunks)
	}

	// One frame bigger than REL_MAX still gets its own chunk.
	big := AppendFrame(nil, ExtShopBuy, make([]byte, RelMax))
	var got int
	SplitFrames(big, func(c []byte) { got = len(c) })
	if got != len(big) {
		t.Fatalf("big frame chunk = %d, want %d", got, len(big))
	}
}

func TestIsUnreliableOp(t *testing.T) {
	if !IsUnreliableOp(OpState) || !IsUnreliableOp(OpTickEnd) {
		t.Fatal("STATE and TICK_END are unreliable")
	}
	if IsUnreliableOp(OpWelcome) || IsUnreliableOp(OpReject) || IsUnreliableOp(ExtChat) {
		t.Fatal("only STATE and TICK_END are unreliable")
	}
}

var (
	sinkFrame Frame
	sinkData  Data
	sinkBytes []byte
)

func TestHotPathsZeroAlloc(t *testing.T) {
	state := unhex(t, stateHex)
	if got := testing.AllocsPerRun(100, func() {
		sinkFrame, _, _ = DecodeFrame(state)
	}); got != 0 {
		t.Fatalf("DecodeFrame: %v allocs/op", got)
	}

	records := make([]byte, 48*StateRecordSize)
	dst := make([]byte, 0, 1024)
	if got := testing.AllocsPerRun(100, func() {
		sinkBytes = AppendState(dst[:0], 1, records)
	}); got != 0 {
		t.Fatalf("AppendState: %v allocs/op", got)
	}
	if got := testing.AllocsPerRun(100, func() {
		sinkBytes = AppendTickEnd(dst[:0], 1, 2, 3, 4, 5, 6)
	}); got != 0 {
		t.Fatalf("AppendTickEnd: %v allocs/op", got)
	}
	if got := testing.AllocsPerRun(100, func() {
		sinkBytes = AppendWelcome(dst[:0], 1, 2, 3, 4, "raccoon")
	}); got != 0 {
		t.Fatalf("AppendWelcome: %v allocs/op", got)
	}

	data := unhex(t, dataDgramHex)
	scratch := make([]Rel, 0, 4)
	if got := testing.AllocsPerRun(100, func() {
		sinkData, _ = DecodeData(data, scratch)
	}); got != 0 {
		t.Fatalf("DecodeData: %v allocs/op", got)
	}
}

func TestLengthOverflowPanics(t *testing.T) {
	cases := []struct {
		name string
		fn   func()
	}{
		{"frame", func() { AppendFrame(nil, ExtShopBuy, make([]byte, math.MaxUint16)) }},
		{"rel", func() { AppendRel(nil, 1, make([]byte, math.MaxUint16+1)) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("no panic")
				}
			}()
			c.fn()
		})
	}
}

func BenchmarkAppendState(b *testing.B) {
	records := make([]byte, 48*StateRecordSize)
	dst := make([]byte, 0, 1024)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dst = AppendState(dst[:0], 1, records)
	}
	sinkBytes = dst
}

func BenchmarkAppendTickEnd(b *testing.B) {
	dst := make([]byte, 0, 64)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dst = AppendTickEnd(dst[:0], 1, 2, 3, 4, 5, 6)
	}
	sinkBytes = dst
}

func BenchmarkAppendWelcome(b *testing.B) {
	dst := make([]byte, 0, 64)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		dst = AppendWelcome(dst[:0], 1, 2, 3, 4, "raccoon")
	}
	sinkBytes = dst
}

func BenchmarkDecodeFrameState(b *testing.B) {
	raw := unhex(b, stateHex)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sinkFrame, _, _ = DecodeFrame(raw)
	}
}

func BenchmarkDecodeData(b *testing.B) {
	raw := unhex(b, dataDgramHex)
	scratch := make([]Rel, 0, 4)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sinkData, _ = DecodeData(raw, scratch)
	}
}
