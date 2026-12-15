package main

import "testing"

// TestItRuns runs the example: it needs no service, so CI keeps it working
// rather than only compiling. A failure inside exits through log.Fatal.
func TestItRuns(t *testing.T) { main() }
