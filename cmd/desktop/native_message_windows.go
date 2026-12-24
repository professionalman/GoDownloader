//go:build windows

package main

import (
	"log"
	"unsafe"

	"golang.org/x/sys/windows"
)

// showErrorMessage shows a native error box and returns when the user has closed it.
func showErrorMessage(title, text string) {
	nativeMessageBox(title, text, windows.MB_OK|windows.MB_ICONERROR)
}

// showInfoMessage shows a native information box and returns when the user has closed it.
func showInfoMessage(title, text string) {
	nativeMessageBox(title, text, windows.MB_OK|windows.MB_ICONINFORMATION)
}

// askYesNo asks a question whose preselected answer is No. Without a desktop to ask on, the answer is No.
func askYesNo(title, text string) bool {
	const idYes = 6
	return nativeMessageBox(title, text, windows.MB_YESNO|windows.MB_DEFBUTTON2|windows.MB_ICONWARNING) == idYes
}

func nativeMessageBox(title, text string, flags uint32) int32 {
	if !hasVisibleDesktop() {
		log.Printf("Desktop: no desktop to show a message on: %s: %s", title, text)
		return 0
	}
	titlePtr, err := windows.UTF16PtrFromString(title)
	if err != nil {
		return 0
	}
	textPtr, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return 0
	}
	answer, _ := windows.MessageBox(0, textPtr, titlePtr, flags|windows.MB_SETFOREGROUND)
	return answer
}

var (
	user32                        = windows.NewLazySystemDLL("user32.dll")
	procGetProcessWindowStation   = user32.NewProc("GetProcessWindowStation")
	procGetUserObjectInformationW = user32.NewProc("GetUserObjectInformationW")
)

// hasVisibleDesktop reports whether a user can see and close a window of this process. In a service session a message
// box would wait forever for a click that nobody can make.
func hasVisibleDesktop() bool {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err == nil && session == 0 {
		return false
	}
	const (
		uoiFlags   = 1
		wsfVisible = 1
	)
	var info struct {
		inherit, reserved int32
		flags             uint32
	}
	station, _, _ := procGetProcessWindowStation.Call()
	ok, _, _ := procGetUserObjectInformationW.Call(station, uoiFlags, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), 0)
	return ok == 0 || info.flags&wsfVisible != 0
}
