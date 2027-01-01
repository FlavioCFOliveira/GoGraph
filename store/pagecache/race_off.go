//go:build !race

package pagecache

// raceBuild reports the race-visible build; see race_on.go. In this build a
// fill reads straight into the frame, which is FILLING after FREE under its
// exclusive latch (Arena.Frame's plain-access rule).
const raceBuild = false
