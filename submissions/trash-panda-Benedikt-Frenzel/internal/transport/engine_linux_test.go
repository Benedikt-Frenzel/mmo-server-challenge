//go:build linux

package transport_test

import (
	"net"
	"testing"
	"time"

	"trash-panda/internal/engine"
	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

func TestEngineLinuxFanLoopBindsWorkerThreads(t *testing.T) {
	const workers = 4
	a := transport.NewLinuxUDPAdapter(workers)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	transport.RequireDeferredRingForTest(t, a)

	e := engine.New(engine.Config{Workers: workers, MaxPlayers: workers, HotspotSeed: 42}, terrain.Generate(7), a, nil)
	defer e.Close()
	var clients [workers]*net.UDPConn
	var sessions [workers]uint32
	for w := range clients {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: transport.LocalPortForTest(a, w)})
		if err != nil {
			t.Fatalf("worker %d: DialUDP: %v", w, err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		clients[w] = conn
		sessions[w] = transport.HandshakeForTest(t, conn)
		d, at := protocol.AppendDataHeader(nil, sessions[w], 0, 0, 1, 0, 1)
		d = protocol.AppendRel(d, 1, protocol.AppendHelloFrame(nil, "panda"))
		protocol.SetNRel(d, at, 1)
		if _, err := conn.Write(d); err != nil {
			t.Fatalf("worker %d: write HELLO frame: %v", w, err)
		}
	}

	var buf [protocol.DGramMax]byte
	readTick := func(w int, deadline time.Time) (protocol.Data, error) {
		t.Helper()
		if err := clients[w].SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		n, err := clients[w].Read(buf[:])
		if err != nil {
			return protocol.Data{}, err
		}
		d, err := protocol.DecodeData(buf[:n], nil)
		if err != nil || d.Session != sessions[w] {
			t.Fatalf("worker %d: DATA session=%d, want %d, decode error=%v", w, d.Session, sessions[w], err)
		}
		return d, nil
	}

	// Tick until the asynchronous receive loops have delivered every HELLO.
	deadline := time.Now().Add(5 * time.Second)
	for w := range clients {
		for {
			e.StepTick(time.Now())
			_, err := readTick(w, time.Now().Add(5*time.Millisecond))
			if err == nil {
				break
			}
			if ne, ok := err.(net.Error); !ok || !ne.Timeout() || time.Now().After(deadline) {
				t.Fatalf("worker %d: no initial DATA: %v", w, err)
			}
		}
	}

	for range 5 {
		tick := e.Tick()
		e.StepTick(time.Now())
		for w := range clients {
			deadline := time.Now().Add(time.Second)
			for {
				d, err := readTick(w, deadline)
				if err != nil {
					t.Fatalf("worker %d: no DATA for tick %d: %v", w, tick, err)
				}
				if d.Tick == tick {
					break
				}
			}
		}
	}
	if bound, single := transport.WorkerBindingsForTest(a); bound != workers || single != workers {
		t.Fatalf("bound=%d single_issuer=%d, want %d of each", bound, single, workers)
	}
	if drops, errs := a.SendStats(); drops != 0 || errs != 0 {
		t.Fatalf("drops=%d errors=%d, want zero; -EEXIST counts here", drops, errs)
	}
}
