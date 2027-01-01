//go:build !windows

package main

import "time"

// The baseline is measured on Windows only. Elsewhere these values are 0 and are not compared.
func privateMemory() float64 { return 0 }

func privateMemoryOf(int) (memory func() float64, done func()) { return privateMemory, func() {} }

func cpuTime() time.Duration { return 0 }
