//go:build !windows

package main

import "time"

// The baseline is measured on Windows only. Elsewhere these two values are 0 and are not compared.
func privateMemory() float64 { return 0 }
func cpuTime() time.Duration { return 0 }
