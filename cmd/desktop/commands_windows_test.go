//go:build windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"golang.org/x/sys/windows"
)

const testInstanceEnv = "GODOWNLOADER_TEST_INSTANCE_ID"

func init() { testChild = runTestChild }

// runTestChild is a process of its own: "start" is a start of the program with the given arguments, the other modes are
// a running copy without a window, a core or user data.
func runTestChild(mode string) int {
	if mode == "browser" {
		return runBrowserTestChild()
	}
	singleInstanceID = os.Getenv(testInstanceEnv)
	if singleInstanceID == "" {
		panic("a test must not use the real instance ID")
	}
	if mode == "start" {
		return runDesktop(os.Args[1:])
	}

	lifecycle := NewDesktopLifecycle()
	noMessage := func(title, text string) { fmt.Println("MESSAGE", title, text) }
	var running atomic.Pointer[DesktopService]
	wailsApp := newWailsApp(lifecycle, newWailsErrors(lifecycle.IsQuitting, lifecycle.saveAndStop, noMessage), &running)
	service := NewDesktopService(nil, os.Getenv("APPDATA"))
	service.setLifecycle(lifecycle)
	lifecycle.SetWailsContext(wailsApp, nil, nil)
	running.Store(service)
	wailsApp.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		fmt.Println("READY")
		switch mode {
		case "session-end":
			sendToOwnWindow(wmEndSession, 0)
			application.InvokeSync(func() { fmt.Println("STILL RUNNING") })
			sendToOwnWindow(wmEndSession, 1)
		case "panic":
			callPanickingMethod()
			fmt.Println("STILL RUNNING")
			panic("bug in a callback")
		}
	})
	if err := wailsApp.Run(); err != nil {
		fmt.Println("ERROR", err)
		return 1
	}
	fmt.Println("ENDED")
	return 0
}

type panickingService struct{}

func (panickingService) Fail() { panic("bug in one method") }

// callPanickingMethod calls a method the way the page does.
func callPanickingMethod() {
	bindings := application.NewBindings(nil, nil)
	if err := bindings.Add(application.NewService(&panickingService{})); err != nil {
		panic(err)
	}
	const pkg = "downloader/cmd/desktop"
	for _, name := range []string{pkg + ".panickingService.Fail", "main.panickingService.Fail"} {
		if method := bindings.Get(&application.CallOptions{MethodName: name}); method != nil {
			_, err := method.Call(context.Background(), nil)
			fmt.Println("CALL FAILED:", err != nil)
		}
	}
}

// sendToOwnWindow sends a message to the hidden main window of this process, never to another program.
func sendToOwnWindow(msg uint32, wParam uintptr) {
	var target windows.HWND
	callback := windows.NewCallback(func(hwnd windows.HWND, _ uintptr) uintptr {
		var pid uint32
		_, _ = windows.GetWindowThreadProcessId(hwnd, &pid)
		name := make([]uint16, 64)
		n, _ := windows.GetClassName(hwnd, &name[0], int32(len(name)))
		if pid == windows.GetCurrentProcessId() && windows.UTF16ToString(name[:n]) == "WailsWebviewWindow" {
			target = hwnd
			return 0
		}
		return 1
	})
	_ = windows.EnumWindows(callback, nil)
	if target == 0 {
		panic("the hidden window was not found")
	}
	user32.NewProc("SendMessageW").Call(uintptr(target), uintptr(msg), wParam, 0)
}

type childProcess struct {
	cmd   *exec.Cmd
	lines chan string // closed when the process has closed its output
}

func startChild(t *testing.T, mode, instanceID, appData string, args ...string) *childProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), testChildEnv+"="+mode, testInstanceEnv+"="+instanceID, "APPDATA="+appData)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &childProcess{cmd: cmd, lines: make(chan string, 100)}
	go func() {
		defer close(c.lines)
		for s := bufio.NewScanner(out); s.Scan(); {
			c.lines <- s.Text()
		}
	}()
	return c
}

func (c *childProcess) waitFor(t *testing.T, want string) {
	t.Helper()
	for line := range c.lines {
		if line == want {
			return
		}
	}
	t.Fatalf("the process ended without %q: %v", want, c.cmd.Wait())
}

// end waits for the process and returns its exit code and remaining output.
func (c *childProcess) end(t *testing.T) (int, []string) {
	t.Helper()
	var rest []string
	for line := range c.lines {
		rest = append(rest, line)
	}
	var exit *exec.ExitError
	if err := c.cmd.Wait(); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return c.cmd.ProcessState.ExitCode(), rest
}

func testInstanceID(t *testing.T) string {
	return fmt.Sprintf("com.godownloader.test.%s.%d.%d", t.Name(), os.Getpid(), time.Now().UnixNano())
}

func TestCommand_EndsTheRunningCopy(t *testing.T) {
	id, data := testInstanceID(t), t.TempDir()
	first := startChild(t, "running", id, data)
	first.waitFor(t, "READY")

	if code, out := startChild(t, "start", id, data, "--trigger-quit").end(t); code != 0 {
		t.Fatalf("the command ended with %d: %q", code, out)
	}
	if code, out := first.end(t); code != 0 || !slices.Contains(out, "ENDED") {
		t.Fatalf("the running copy ended with %d: %q", code, out)
	}
	var status SingleInstanceStatus
	raw, err := os.ReadFile(filepath.Join(data, "single_instance_status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.SecondLaunchCount != 1 || !slices.Contains(status.LastForwardedArgs, "--trigger-quit") {
		t.Fatalf("status = %+v", status)
	}
}

func TestCommand_WithoutARunningCopyStartsNothing(t *testing.T) {
	for _, command := range []string{"--trigger-quit", "--trigger-update", "--trigger-export-support-bundle", "--set-autostart=true"} {
		data := t.TempDir()
		if code, out := startChild(t, "start", testInstanceID(t), data, command).end(t); code != exitNotRunning {
			t.Fatalf("%s ended with %d, want %d: %q", command, code, exitNotRunning, out)
		}
		if left, err := os.ReadDir(data); err != nil || len(left) != 0 {
			t.Fatalf("%s created files: %v %v", command, left, err)
		}
	}
}

// The messages Windows sends at the end of a session, to a real window: a cancelled shutdown changes nothing, a real
// one ends the process inside the message, because Windows may end it right after.
func TestSessionEnd_RealMessages(t *testing.T) {
	c := startChild(t, "session-end", testInstanceID(t), t.TempDir())
	c.waitFor(t, "STILL RUNNING")
	if code, out := c.end(t); code != 0 || strings.Contains(strings.Join(out, "\n"), "ENDED") {
		t.Fatalf("exit code %d, output %q", code, out)
	}
}

// A panic in a method called by the page fails only that call. A panic anywhere else in Wails ends the program, but not
// before the user was told.
func TestPanics_InWailsCallbacks(t *testing.T) {
	c := startChild(t, "panic", testInstanceID(t), t.TempDir())
	c.waitFor(t, "CALL FAILED: true")
	c.waitFor(t, "STILL RUNNING")
	code, out := c.end(t)
	if code != 1 || len(out) == 0 || !strings.HasPrefix(out[0], "MESSAGE "+startErrorTitle) {
		t.Fatalf("exit code %d, output %q", code, out)
	}
}
