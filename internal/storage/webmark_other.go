//go:build !windows

package storage

// MarkFromWeb does nothing: the mark exists on Windows only.
func MarkFromWeb(path, source string) error { return nil }
