//go:build !windows

// Package power keeps the PC awake, tells whether it is plugged in, and puts it to sleep or shuts it down. Only on Windows.
package power

import "errors"

// Awake does nothing on this system.
type Awake struct{}

// NewAwake returns a request that does nothing.
func NewAwake(string) *Awake { return &Awake{} }

// Set does nothing.
func (*Awake) Set(bool) error { return nil }

// PluggedIn is always true.
func PluggedIn() bool { return true }

// ErrOthersSignedIn means that the PC was not shut down because somebody else is signed in too.
var ErrOthersSignedIn = errors.New("another user is signed in on this PC")

// ShutDown is not possible on this system.
func ShutDown() error { return errors.New("only on Windows") }
