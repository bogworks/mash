//go:build !linux && !darwin

package main

import "testing"

// startOf knows no start time on this OS.
func startOf(*testing.T, int) (string, bool) { return "", false }
