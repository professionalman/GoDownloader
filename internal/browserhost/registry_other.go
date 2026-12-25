//go:build !windows

package browserhost

import "errors"

// UserRegistry has no entries outside of Windows.
type UserRegistry struct{}

func (UserRegistry) Get(string) (string, error) { return "", nil }

func (UserRegistry) Set(string, string) error {
	return errors.New("browsers can only be connected on Windows")
}

func (UserRegistry) Delete(string) error { return nil }
