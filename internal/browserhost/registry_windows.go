package browserhost

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

// UserRegistry is the part of the Windows registry that belongs to the current user.
type UserRegistry struct{}

func (UserRegistry) Get(key string) (string, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer k.Close()
	value, _, err := k.GetStringValue("")
	if errors.Is(err, registry.ErrNotExist) || errors.Is(err, registry.ErrUnexpectedType) {
		return "", nil
	}
	return value, err
}

func (UserRegistry) Set(key, value string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue("", value)
}

func (UserRegistry) Delete(key string) error {
	return registry.DeleteKey(registry.CURRENT_USER, key)
}
