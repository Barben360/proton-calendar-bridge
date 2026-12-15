//go:build (!linux && !windows && !darwin) || !cgo

// Command pcb-ui is the desktop app of pcb. Only the Linux, Windows
// and macOS builds with cgo exist.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "pcb-ui is not supported on this system yet")
	os.Exit(2)
}
