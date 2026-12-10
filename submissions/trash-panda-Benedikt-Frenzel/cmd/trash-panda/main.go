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
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"

	"trash-panda/internal/engine"
	"trash-panda/internal/game"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// config is the server's settings after flags and environment are merged.
type config struct {
	port        int
	seed        uint64
	terrainPath string
	workers     int
	maxPlayers  int
	pprofAddr   string
}

// parseConfig reads args and the environment. A flag given on the command line
// wins over its environment variable (PORT, HOTSPOT_SEED).
func parseConfig(args []string) (config, error) {
	fs := flag.NewFlagSet("trash-panda", flag.ContinueOnError)
	port := fs.Int("port", 7000, "base UDP port; the server binds port..port+15")
	seed := fs.Uint64("seed", 42, "hotspot seed")
	terrainPath := fs.String("terrain", "terrain.txt", "terrain map file")
	workers := fs.Int("workers", runtime.NumCPU(), "fan-out worker pool size")
	maxPlayers := fs.Int("max-players", 65536, "preallocated player slots")
	pprofAddr := fs.String("pprof", "", "pprof HTTP listen address (e.g. localhost:6060); empty disables it")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if !set["port"] {
		v, err := envInt("PORT", *port)
		if err != nil {
			return config{}, err
		}
		*port = v
	}
	if !set["seed"] {
		v, err := envUint64("HOTSPOT_SEED", *seed)
		if err != nil {
			return config{}, err
		}
		*seed = v
	}
	if *port < 1 {
		return config{}, fmt.Errorf("port must be >= 1, got %d", *port)
	}
	if *workers < 1 {
		return config{}, fmt.Errorf("workers must be >= 1, got %d", *workers)
	}
	if *maxPlayers < 1 {
		return config{}, fmt.Errorf("max-players must be >= 1, got %d", *maxPlayers)
	}
	return config{
		port:        *port,
		seed:        *seed,
		terrainPath: *terrainPath,
		workers:     min(*workers, transport.MaxPorts),
		maxPlayers:  *maxPlayers,
		pprofAddr:   *pprofAddr,
	}, nil
}

func run() error {
	cfg, err := parseConfig(os.Args[1:])
	if err != nil {
		return err
	}

	m, err := terrain.Load(cfg.terrainPath)
	if err != nil {
		return fmt.Errorf("load terrain: %w", err)
	}
	if err := m.Validate(); err != nil {
		return fmt.Errorf("invalid terrain %s: %w", cfg.terrainPath, err)
	}

	if cfg.pprofAddr != "" {
		runtime.SetBlockProfileRate(1000)
		ln, err := net.Listen("tcp", cfg.pprofAddr)
		if err != nil {
			return fmt.Errorf("pprof listen on %s: %w", cfg.pprofAddr, err)
		}
		srv := &http.Server{}
		defer srv.Close()
		log.Printf("pprof listening on %s", ln.Addr())
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("pprof: %v", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tx := transport.NewLinuxUDPAdapter(cfg.workers)
	tx.SetMaxSessions(cfg.maxPlayers)
	if err := tx.Start(cfg.port); err != nil {
		return fmt.Errorf("start transport on port %d: %w", cfg.port, err)
	}
	defer tx.Close()
	activeRings, totalRings := tx.UringRings()
	fixedFiles, _ := tx.FixedFiles()
	log.Printf("listening on udp %d..%d workers=%d io_uring=%d/%d fixed=%d/%d send=%s flags=%s",
		cfg.port, cfg.port+transport.MaxPorts-1, cfg.workers,
		activeRings, totalRings, fixedFiles, totalRings, tx.SendMode(), tx.RingFlags())
	stopOnCancel := context.AfterFunc(ctx, tx.Stop)
	defer stopOnCancel()

	defer func() {
		dropped, errs := tx.SendStats()
		waits, waitNanos := tx.SendWaitStats()
		if dropped > 0 || errs > 0 || waits > 0 {
			log.Printf("send pressure: %d datagrams dropped, %d send errors, %d POLLOUT waits totalling %d ms",
				dropped, errs, waits, waitNanos/1e6)
		}
	}()

	eng := engine.New(engine.Config{
		MaxPlayers:  cfg.maxPlayers,
		Workers:     cfg.workers,
		HotspotSeed: cfg.seed,
	}, m, tx, game.New(m, cfg.maxPlayers))
	if err := eng.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func envInt(name string, def int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not an integer", name, v)
	}
	return n, nil
}

func envUint64(name string, def uint64) (uint64, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a u64", name, v)
	}
	return n, nil
}
