//go:build race

package inventory

// raceEnabled: the race detector slows pure-Go SQLite ~30x and distorts heap
// numbers, so large memory-bound tests skip under -race.
const raceEnabled = true
