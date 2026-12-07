package transport

import (
	"testing"

	"trash-panda/internal/protocol"
)

var (
	addrA = Addr{IP: [4]byte{127, 0, 0, 1}, Port: 40000}
	addrB = Addr{IP: [4]byte{127, 0, 0, 1}, Port: 40001}
)

// testClient drives the client half of the protocol against an
// InMemoryAdapter, exactly like tide-bot's ClientConn does.
type testClient struct {
	a        *InMemoryAdapter
	sock     int
	addr     Addr
	nonce    uint64
	cookie   uint64
	session  uint32
	nextSeq  uint32 // next reliable seq this client sends
	recvNext uint32 // next reliable seq this client expects
}

func newTestClient(a *InMemoryAdapter, addr Addr, nonce uint64) *testClient {
	return &testClient{a: a, addr: addr, nonce: nonce, nextSeq: 1, recvNext: 1}
}

func (c *testClient) inject(d []byte) { c.a.Inject(c.sock, c.addr, d) }

// hello sends HELLO and records the CHALLENGE cookie.
func (c *testClient) hello(t *testing.T) {
	t.Helper()
	c.inject(protocol.AppendHello(nil, c.nonce))
	sent := c.a.TakeSent(nil)
	if len(sent) != 1 {
		t.Fatalf("HELLO got %d replies, want 1", len(sent))
	}
	if len(sent[0].Data) >= protocol.HelloMin {
		t.Fatalf("CHALLENGE is %d bytes, must be smaller than HELLO (%d)", len(sent[0].Data), protocol.HelloMin)
	}
	n, cookie, err := protocol.DecodeChallenge(sent[0].Data)
	if err != nil || n != c.nonce {
		t.Fatalf("CHALLENGE nonce %#x, %v; want %#x", n, err, c.nonce)
	}
	c.cookie = cookie
}

// connect sends CONNECT and records the ACCEPT session.
func (c *testClient) connect(t *testing.T) {
	t.Helper()
	c.inject(protocol.AppendConnect(nil, c.nonce, c.cookie))
	sent := c.a.TakeSent(nil)
	if len(sent) != 1 {
		t.Fatalf("CONNECT got %d replies, want 1", len(sent))
	}
	n, sid, err := protocol.DecodeAccept(sent[0].Data)
	if err != nil || n != c.nonce || sid == 0 {
		t.Fatalf("ACCEPT nonce %#x session %d, %v", n, sid, err)
	}
	c.session = sid
}

// sendData injects one DATA datagram with the given reliable messages.
func (c *testClient) sendData(t *testing.T, ack uint32, seqs []uint32, bodies [][]byte, unrel []byte) {
	t.Helper()
	d, at := protocol.AppendDataHeader(nil, c.session, ack, 0, c.nextSeq, 0, 1)
	for i, s := range seqs {
		d = protocol.AppendRel(d, s, bodies[i])
	}
	protocol.SetNRel(d, at, uint16(len(seqs)))
	d = append(d, unrel...)
	c.inject(d)
}

// send queues whole frames as one reliable message.
func (c *testClient) send(t *testing.T, frames ...[]byte) {
	t.Helper()
	var body []byte
	for _, f := range frames {
		body = append(body, f...)
	}
	c.sendData(t, c.recvNext, []uint32{c.nextSeq}, [][]byte{body}, nil)
	c.nextSeq++
}

// ack acknowledges everything the server sent so far.
func (c *testClient) ack(t *testing.T) {
	t.Helper()
	c.sendData(t, c.recvNext, nil, nil, nil)
}

func (c *testClient) bye(t *testing.T) {
	t.Helper()
	c.inject(protocol.AppendBye(nil, c.session))
}

func takeOwned(a *InMemoryAdapter) [][]byte {
	sent := a.TakeSent(nil)
	out := make([][]byte, len(sent))
	for i := range sent {
		out[i] = append([]byte(nil), sent[i].Data...)
	}
	return out
}

func decodeData(t *testing.T, d []byte) protocol.Data {
	t.Helper()
	data, err := protocol.DecodeData(d, make([]protocol.Rel, 0, 8))
	if err != nil {
		t.Fatalf("DecodeData: %v", err)
	}
	return data
}
