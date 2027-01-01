// Package power keeps the PC awake, tells whether it is plugged in, and puts it to sleep or shuts it down.
package power

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procPowerCreateRequest   = kernel32.NewProc("PowerCreateRequest")
	procPowerSetRequest      = kernel32.NewProc("PowerSetRequest")
	procPowerClearRequest    = kernel32.NewProc("PowerClearRequest")
	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
)

const (
	simpleReason   = 1 // POWER_REQUEST_CONTEXT_SIMPLE_STRING
	systemRequired = 1 // PowerRequestSystemRequired: no sleep while the PC is idle. The screen may turn off.
)

// reasonContext is REASON_CONTEXT with a plain text. The other form of the union is longer.
type reasonContext struct {
	version uint32
	flags   uint32
	text    *uint16
	_       [16]byte
}

// Awake keeps the PC from falling asleep while nobody uses it. Closing the lid or choosing Sleep still works.
type Awake struct {
	reason string

	mu      sync.Mutex
	request windows.Handle
	on      bool
}

// NewAwake returns a request that is off. Windows shows reason in "powercfg /requests".
func NewAwake(reason string) *Awake { return &Awake{reason: reason} }

// Set turns the request on or off. It ends by itself when the program ends.
func (a *Awake) Set(on bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if on == a.on {
		return nil
	}
	if a.request == 0 {
		text, err := windows.UTF16PtrFromString(a.reason)
		if err != nil {
			return err
		}
		h, _, err := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&reasonContext{flags: simpleReason, text: text})))
		if windows.Handle(h) == windows.InvalidHandle {
			return fmt.Errorf("PowerCreateRequest: %w", err)
		}
		a.request = windows.Handle(h)
	}
	proc := procPowerClearRequest
	if on {
		proc = procPowerSetRequest
	}
	if ok, _, err := proc.Call(uintptr(a.request), systemRequired); ok == 0 {
		return fmt.Errorf("%s: %w", proc.Name, err)
	}
	a.on = on
	return nil
}

// powerStatus is SYSTEM_POWER_STATUS.
type powerStatus struct {
	line, battery, percent, saver byte
	left, full                    uint32
}

// PluggedIn reports whether the PC runs on mains power. A PC without a battery always does, and so does one that does not
// say it.
func PluggedIn() bool {
	var s powerStatus
	ok, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&s)))
	return ok == 0 || s.line != 0
}
