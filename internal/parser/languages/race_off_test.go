//go:build !race

package languages

// raceDetectorOn widens timing limits, which the race detector would
// otherwise measure instead of the code.
const raceDetectorOn = false
