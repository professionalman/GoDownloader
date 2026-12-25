package storage

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// bootIDAddress is KUSER_SHARED_DATA.BootId, which Windows shows to every process at this fixed address: "Boot sequence,
// incremented for each boot attempt by the OS loader".
const bootIDAddress = 0x7FFE0000 + 0x2C4

// systemTimeOfDay is SYSTEM_TIMEOFDAY_INFORMATION. A change of the clock moves bootTime and bootTimeBias alike.
type systemTimeOfDay struct {
	bootTime, currentTime, timeZoneBias int64
	timeZoneID, reserved                uint32
	bootTimeBias, sleepTimeBias         int64
}

// windowsSession identifies the run of Windows since it was started, or is "" when that is unknown. The number of the boot
// could repeat when Windows is restored from a backup, and the time when the clock of the PC has no battery; not both.
//
// The fast startup of Windows continues the former session with its memory, so nothing that was written is lost with it. When
// that is not possible, for example after a power cut, Windows boots and the session is another one.
func windowsSession() string {
	var bootID uint32
	var read uintptr
	if err := windows.ReadProcessMemory(windows.CurrentProcess(), bootIDAddress, (*byte)(unsafe.Pointer(&bootID)), unsafe.Sizeof(bootID), &read); err != nil || bootID == 0 {
		return ""
	}
	var t systemTimeOfDay
	if err := windows.NtQuerySystemInformation(windows.SystemTimeOfDayInformation, unsafe.Pointer(&t), uint32(unsafe.Sizeof(t)), nil); err != nil || t.bootTime == 0 {
		return ""
	}
	return fmt.Sprintf("%d-%d", bootID, t.bootTime-t.bootTimeBias)
}

// processStart is when the process began. Together with its ID it identifies the process: Windows uses the IDs again.
func processStart(process windows.Handle) (int64, error) {
	var created, exited, kernel, user windows.Filetime
	err := windows.GetProcessTimes(process, &created, &exited, &kernel, &user)
	return created.Nanoseconds(), err
}

func ownStart() (int64, error) { return processStart(windows.CurrentProcess()) }

// waitForProcess returns nil when the process has ended. Windows has closed all its handles by then.
func waitForProcess(id int, start int64, deadline time.Time) error {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(id))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil // there is no such process
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	if started, err := processStart(h); err != nil || started != start {
		return err // nil: another process has the ID now
	}
	event, err := windows.WaitForSingleObject(h, uint32(max(time.Until(deadline), 0)/time.Millisecond))
	if err == nil && event != windows.WAIT_OBJECT_0 {
		err = errors.New("the process is still running")
	}
	return err
}

// waitForFile returns nil when no program has the file open.
func waitForFile(path string, deadline time.Time) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	for {
		h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err == nil {
			return windows.CloseHandle(h)
		}
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil // it was being deleted
		}
		if !isHeldOpen(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}
