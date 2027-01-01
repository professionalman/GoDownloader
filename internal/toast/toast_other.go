//go:build !windows

package toast

import (
	"errors"
	"time"
)

// Notifier shows nothing on this system.
type Notifier struct{}

// New always fails on this system.
func New(App) (*Notifier, error) { return nil, errors.New("notifications exist only on Windows") }

// Show is never called, because New always fails.
func (*Notifier) Show(Toast) error { return ErrSwitchedOff }

// Clear is never called, because New always fails.
func (*Notifier) Clear(time.Duration) error { return nil }
