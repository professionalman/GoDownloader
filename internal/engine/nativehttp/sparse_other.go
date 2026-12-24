//go:build !windows

package nativehttp

import "os"

// Other systems do not fill gaps in a file, and a file written in full is not sparse any more.

func markSparse(*os.File) error { return nil }

func clearSparse(string) error { return nil }

func unwrittenAllocation(string, int64) int64 { return 0 }
