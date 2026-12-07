// Command gen-terrain writes terrain.txt from the deterministic generator.
package main

import (
	"flag"
	"log"

	"trash-panda/internal/terrain"
)

func main() {
	seed := flag.Uint64("seed", 1, "map seed")
	out := flag.String("out", "terrain.txt", "output path")
	flag.Parse()
	if err := terrain.Generate(*seed).Save(*out); err != nil {
		log.Fatal(err)
	}
}
