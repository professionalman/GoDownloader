package power

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// executionState asks Windows what all programs together require at the moment.
func executionState(t *testing.T) uint32 {
	t.Helper()
	var state uint32
	const systemExecutionState = 16
	r, _, _ := windows.NewLazySystemDLL("powrprof.dll").NewProc("CallNtPowerInformation").Call(
		systemExecutionState, 0, 0, uintptr(unsafe.Pointer(&state)), unsafe.Sizeof(state))
	if r != 0 {
		t.Fatalf("CallNtPowerInformation: %#x", r)
	}
	return state
}

func TestAwakeIsSeenByWindows(t *testing.T) {
	const required = 1 // ES_SYSTEM_REQUIRED
	before := executionState(t) & required
	a := NewAwake("test of GoDownloader")
	for range 2 { // the second time uses the same request again
		for range 2 { // twice the same is fine
			if err := a.Set(true); err != nil {
				t.Fatal(err)
			}
		}
		if executionState(t)&required == 0 {
			t.Fatal("Windows does not keep the PC awake")
		}
		if err := a.Set(false); err != nil {
			t.Fatal(err)
		}
		// Another program may keep the PC awake too, for example one that plays music.
		if before == 0 && executionState(t)&required != 0 {
			t.Error("the request did not end")
		}
	}
}

func TestSizesMatchWindows(t *testing.T) {
	if got := unsafe.Sizeof(reasonContext{}); got != 32 {
		t.Errorf("REASON_CONTEXT has 32 bytes, not %d", got)
	}
	if got := unsafe.Sizeof(powerStatus{}); got != 12 {
		t.Errorf("SYSTEM_POWER_STATUS has 12 bytes, not %d", got)
	}
	PluggedIn() // either answer is right
}
