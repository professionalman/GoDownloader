//go:build !windows

package main

import "os"

// openHandles returns the number of open files of this process, or 0 where the system does not tell.
func openHandles() int {
	entries, _ := os.ReadDir("/proc/self/fd")
	return len(entries)
}
