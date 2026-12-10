//go:build linux

package transport

var (
	LocalPortForTest           = (*LinuxUDPAdapter).localPort
	HandshakeForTest           = handshakeLinux
	RequireDeferredRingForTest = requireDeferredRing
)

func WorkerBindingsForTest(a *LinuxUDPAdapter) (bound, single int) {
	single, _ = a.boundRings()
	return int(a.boundCount.Load()), single
}
