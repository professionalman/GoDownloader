package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"downloader/extension"
	"downloader/internal/browserhost"
	"downloader/internal/config"
	"downloader/internal/job"
	"downloader/internal/runtimeguard"

	"golang.org/x/sys/windows"
)

const testQuitFile = "quit-test-program"

// runBrowserTestChild is GoDownloader.exe as the browser starts it, and also the program that it starts then: the real
// core and service without a window. That one runs until the test creates the quit file.
func runBrowserTestChild() int {
	if code, handled := runInformationCommand(os.Args[1:]); handled {
		return code
	}
	appData := os.Getenv("APPDATA")
	if !strings.Contains(appData, "TestBrowser") {
		panic("a test must not use the real data folder")
	}
	root, err := ResolveDesktopDataRoot()
	if err != nil {
		return 1
	}
	cfg := config.New()
	cfg.DownloadDir, cfg.DataDir = filepath.Join(root, "downloads"), filepath.Join(root, "data")
	core, err := startDesktopCore(cfg, filepath.Join(root, "downloader.db"))
	if err != nil {
		return 1
	}
	lifecycle := NewDesktopLifecycle()
	lifecycle.SetWailsContext(nil, nil, core.App())
	lifecycle.ListenToBrowsers(root, NewDesktopService(core.App(), root).answerBrowser)
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(appData, testQuitFile)); err == nil {
			break
		}
	}
	lifecycle.RequestQuit()
	return 0
}

// From the message of the browser to the stored download, with GoDownloader closed at first. The browser here ends
// everything it has started together with the host.
func TestBrowser_ClickStartsGoDownloader(t *testing.T) {
	appData := t.TempDir()
	root := filepath.Join(appData, "GoDownloader")
	const address = "http://127.0.0.1:9/from-the-browser.bin"

	click := func(message string) browserhost.Response {
		t.Helper()
		browserJob := newKillOnCloseJob(t)
		defer windows.CloseHandle(browserJob)
		cmd := exec.CommandContext(t.Context(), os.Args[0], "chrome-extension://"+extension.ID+"/", "--parent-window=0")
		cmd.Env = append(os.Environ(), testChildEnv+"=browser", "APPDATA="+appData)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(process)
		if err := windows.AssignProcessToJobObject(browserJob, process); err != nil {
			t.Fatal(err)
		}
		if _, err := in.Write(append(binary.LittleEndian.AppendUint32(nil, uint32(len(message))), message...)); err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(out) // ends with the host, not with the program it started
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if len(answer) < 4 || int(binary.LittleEndian.Uint32(answer)) != len(answer)-4 {
			t.Fatalf("not one message: %q", answer)
		}
		var resp browserhost.Response
		if err := json.Unmarshal(answer[4:], &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}
	defer os.WriteFile(filepath.Join(appData, testQuitFile), nil, 0o644)

	if resp := click(`{"v":1,"type":"ping"}`); !resp.OK || resp.Running {
		t.Fatalf("while GoDownloader is closed: %+v", resp)
	}
	if _, err := os.Stat(root); err == nil {
		t.Fatal("asking for the state created the data folder")
	}
	site := newTakeoverSite(t)
	offer, err := json.Marshal(site.offer("1", "/file.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if resp := click(string(offer)); !resp.OK {
		t.Fatalf("take: %+v", resp)
	}
	if resp := click(`{"v":1,"type":"add","kind":"link","url":"` + address + `"}`); !resp.OK {
		t.Fatalf("add: %+v", resp)
	}
	if resp := click(`{"v":1,"type":"ping"}`); !resp.OK || !resp.Running {
		t.Fatalf("GoDownloader did not survive the end of the host: %+v", resp)
	}

	if err := os.WriteFile(filepath.Join(appData, testQuitFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "downloader.db")
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		if guard, err := runtimeguard.Acquire(dbPath); err == nil {
			_ = guard.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the program did not end")
		}
	}
	core, err := startDesktopCore(coreTestConfig(t, root), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Shutdown(5 * time.Second)
	jobs, err := core.App().Manager().List(context.Background())
	if err != nil || len(jobs) != 2 || !slices.ContainsFunc(jobs, func(j job.Job) bool { return j.Source == address }) ||
		!slices.ContainsFunc(jobs, func(j job.Job) bool { return j.Source == site.URL+"/file.bin" }) {
		t.Fatalf("downloads = %+v, %v", jobs, err)
	}
}

func newKillOnCloseJob(t *testing.T) windows.Handle {
	t.Helper()
	jobObject, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
		LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK,
	}}
	if _, err := windows.SetInformationJobObject(jobObject, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		t.Fatal(err)
	}
	return jobObject
}

// After Quit has begun, a click must find no GoDownloader, so that it starts a new one.
func TestBrowser_QuitEndsTheConnection(t *testing.T) {
	root := t.TempDir()
	lifecycle := NewDesktopLifecycle()
	answer := func(context.Context, browserhost.Request) browserhost.Response { return browserhost.Response{OK: true} }
	lifecycle.ListenToBrowsers(root, answer)
	if second, err := browserhost.Listen(root, answer); err == nil {
		second.Close()
		t.Fatal("GoDownloader does not listen")
	}
	lifecycle.RequestQuit()
	second, err := browserhost.Listen(root, answer)
	if err != nil {
		t.Fatalf("still listening after Quit: %v", err)
	}
	second.Close()
}
