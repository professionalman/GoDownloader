package power

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

var procInitiateShutdown = windows.NewLazySystemDLL("advapi32.dll").NewProc("InitiateShutdownW")

// ErrOthersSignedIn means that the PC was not shut down because somebody else is signed in too.
var ErrOthersSignedIn = errors.New("another user is signed in on this PC")

// ShutDown shuts the PC down like the Start menu does. Programs are asked first, so one with unsaved work can stop it.
func ShutDown() error {
	const (
		powerOff      = 0x8                     // SHUTDOWN_POWEROFF
		fastStart     = 0x200                   // SHUTDOWN_HYBRID, used when Windows has it switched on
		byApplication = 0x00040000 | 0x80000000 // SHTDN_REASON_MAJOR_APPLICATION, planned
	)
	if err := allowShutdown(); err != nil {
		return fmt.Errorf("the right to shut down: %w", err)
	}
	r, _, _ := procInitiateShutdown.Call(0, 0, 0, powerOff|fastStart, byApplication)
	switch code := windows.Errno(r); code {
	case windows.ERROR_SUCCESS, windows.ERROR_SHUTDOWN_IN_PROGRESS:
		return nil
	case windows.ERROR_SHUTDOWN_USERS_LOGGED_ON:
		return ErrOthersSignedIn
	default:
		return fmt.Errorf("InitiateShutdown: %w", code)
	}
}

// allowShutdown switches on a right that every user has, but that is off in a new program.
func allowShutdown() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	name, err := windows.UTF16PtrFromString("SeShutdownPrivilege")
	if err != nil {
		return err
	}
	rights := windows.Tokenprivileges{PrivilegeCount: 1}
	rights.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
	if err := windows.LookupPrivilegeValue(nil, name, &rights.Privileges[0].Luid); err != nil {
		return err
	}
	return windows.AdjustTokenPrivileges(token, false, &rights, 0, nil, nil)
}
