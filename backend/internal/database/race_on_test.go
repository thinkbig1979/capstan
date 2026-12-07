//go:build race

package database

// raceBuild lets a test that runs "go run" build its child the same way, so
// the child reuses this binary's compiled packages instead of rebuilding the
// whole dependency tree without -race.
const raceBuild = true
