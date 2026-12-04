//go:build !windows

package nativehttp

func readSystemProxy() *systemProxy { return nil }
