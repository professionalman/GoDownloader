//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procSystemParametersInfoW = user32.NewProc("SystemParametersInfoW")
	procGetDpiForSystem       = user32.NewProc("GetDpiForSystem")
)

// primaryWorkArea returns the room on the main screen without the taskbar, in units of 1/96 inch like the sizes of the
// window, or zeros when Windows does not say.
func primaryWorkArea() (int, int) {
	const spiGetWorkArea = 0x0030
	var area windows.Rect
	if ok, _, _ := procSystemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&area)), 0); ok == 0 {
		return 0, 0
	}
	dpi := 96
	if procGetDpiForSystem.Find() == nil { // since Windows 10 1607
		if got, _, _ := procGetDpiForSystem.Call(); got != 0 {
			dpi = int(got)
		}
	}
	return int(area.Right-area.Left) * 96 / dpi, int(area.Bottom-area.Top) * 96 / dpi
}
