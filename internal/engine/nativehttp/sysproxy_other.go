//go:build !windows

package nativehttp

import "net/url"

func readSystemProxy() *systemProxy { return nil }

func automaticProxy() func(*url.URL) (*url.URL, bool) { return nil }
