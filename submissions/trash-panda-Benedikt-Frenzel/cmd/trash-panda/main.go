// Command trash-panda runs the Trash Panda Tycoon server: it loads the
// terrain map, binds PORT..PORT+15 and drives the 20 Hz engine until it gets
// SIGINT or SIGTERM.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"

	"trash-panda/internal/engine"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	port := flag.Int("port", envInt("PORT", 7000), "base UDP port; the server binds port..port+15")
	seed := flag.Uint64("seed", envUint64("HOTSPOT_SEED", 42), "hotspot seed")
	terrainPath := flag.String("terrain", "terrain.txt", "terrain map file")
	workers := flag.Int("workers", runtime.NumCPU(), "fan-out worker pool size")
	maxPlayers := flag.Int("max-players", 65536, "preallocated player slots")
	flag.Parse()

	m, err := terrain.Load(*terrainPath)
	if err != nil {
		return fmt.Errorf("load terrain: %w", err)
	}
	if err := m.Validate(); err != nil {
		return fmt.Errorf("invalid terrain %s: %w", *terrainPath, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tx := transport.NewLinuxUDPAdapter(*workers)
	if err := tx.Start(*port); err != nil {
		return fmt.Errorf("start transport on port %d: %w", *port, err)
	}
	defer tx.Close()

	eng := engine.New(engine.Config{
		MaxPlayers:  *maxPlayers,
		Workers:     *workers,
		HotspotSeed: *seed,
	}, m, tx, nil)
	if err := eng.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func envInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("%s=%q is not an integer", name, v)
	}
	return n
}

func envUint64(name string, def uint64) uint64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		log.Fatalf("%s=%q is not a u64", name, v)
	}
	return n
}
