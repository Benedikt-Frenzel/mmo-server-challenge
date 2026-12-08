//go:build !linux

package transport

// PinningEnabled is false off Linux: there is no sibling topology to read.
func PinningEnabled() bool { return false }

// PinFanWorker is a no-op off Linux.
func PinFanWorker(int) {}

// PinRecvWorker is a no-op off Linux.
func PinRecvWorker(int) {}
