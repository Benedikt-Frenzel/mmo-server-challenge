# ADR 0002: Pack Layer, Hat, and Emote into the Core `flags` Byte

We encode each Trash Panda's visual transport layer (2 bits), equipped Hat (3 bits), and active Emote/Activity state (3 bits) directly into the 1-byte `flags` field of core `STATE` (`0x82`) and `TICK_END` (`0x87`) frames instead of sending a separate cosmetic extension frame.

## Considered Options

- **Separate extension frame per tick (e.g. `COSMETICS`):** Unlimited hats and states, but adds per-visible-player bytes to every fan-out tick for both humans and bots (due to the no-special-casing rule).
- **Bit-packed core `flags` byte (chosen):** Zero extra bandwidth on the wire while keeping hats, transport modes, and social emotes instantly visible to every player in AOI.

## Consequences

- Hats are capped at 7 equipped styles plus "none" (3 bits), and concurrent activity/emote states at 8 values (3 bits).
- Both server and browser client share the exact same bit layout documented in `SPEC.md`.
