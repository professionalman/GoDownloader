//go:build !windows

package nativehttp

func unwrittenAllocation(string, int64) int64 { return 0 }
