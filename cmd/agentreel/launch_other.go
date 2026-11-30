//go:build !windows

package main

// Only Windows opens a throwaway console window for a double-clicked command-line program.
func launchedFromExplorer() bool { return false }
