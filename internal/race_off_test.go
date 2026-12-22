//go:build !race

package internal

// raceEnabled reports whether the test binary was built with -race.
const raceEnabled = false
