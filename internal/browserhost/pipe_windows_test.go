package browserhost

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const hostProcessEnv = "GODOWNLOADER_TEST_BROWSER_HOST"

// The test binary is also the host process: the value of the variable is the data folder.
func TestMain(m *testing.M) {
	if dataRoot := os.Getenv(hostProcessEnv); dataRoot != "" {
		host := Host{
			DataRoot: dataRoot, Version: "1.2.3", Updating: func() bool { return false },
			Start: func(bool) (<-chan int, error) { return nil, errors.New("not in this test") },
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if host.Run(ctx, os.Args[1:], os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func listen(t *testing.T, dataRoot string, handle func(context.Context, Request) Response) *Server {
	t.Helper()
	s, err := Listen(dataRoot, handle)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func connect(t *testing.T, dataRoot string) *os.File {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	conn, err := dial(ctx, dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestPipe_BetweenTwoProcesses(t *testing.T) {
	dataRoot := t.TempDir()
	got := make(chan Request, 1)
	listen(t, dataRoot, func(_ context.Context, req Request) Response {
		got <- req
		return Response{OK: true, App: "9.9.9", Running: true}
	})
	run := func(origin string) Response {
		cmd := exec.CommandContext(t.Context(), os.Args[0], origin, "--parent-window=0")
		cmd.Env = append(os.Environ(), hostProcessEnv+"="+dataRoot)
		var in, out bytes.Buffer
		if err := writeMessage(&in, json.RawMessage(addMessage)); err != nil {
			t.Fatal(err)
		}
		cmd.Stdin, cmd.Stdout = &in, &out
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return readAnswer(t, &out)
	}

	if resp := run(Origin); !resp.OK || !resp.Running || resp.App != "9.9.9" {
		t.Fatalf("%+v", resp)
	}
	if req := <-got; req.URL != "https://example.com/a.zip" || req.Kind != KindLink {
		t.Fatalf("%+v", req)
	}
	if resp := run("chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/"); resp.OK {
		t.Fatalf("another extension: %+v", resp)
	}
	if len(got) != 0 {
		t.Fatal("the request of another extension arrived")
	}
}

// Every program of this user can open the pipe, so the running GoDownloader checks each message itself.
func TestPipe_ChecksEachMessage(t *testing.T) {
	dataRoot := t.TempDir()
	listen(t, dataRoot, func(context.Context, Request) Response {
		t.Error("an invalid request was carried out")
		return Response{OK: true}
	})
	conn := connect(t, dataRoot)
	if err := writeMessage(conn, json.RawMessage(`{"v":1,"type":"add","kind":"link","url":"file:///C:/a"}`)); err != nil {
		t.Fatal(err)
	}
	data, err := readMessage(conn)
	if err != nil || !strings.Contains(string(data), `"ok":false`) {
		t.Fatalf("%s, %v", data, err)
	}

	tooLong := connect(t, dataRoot)
	if err := binary.Write(tooLong, binary.LittleEndian, uint32(maxMessageSize+1)); err != nil {
		t.Fatal(err)
	}
	if _, err := readMessage(tooLong); !errors.Is(err, io.EOF) {
		t.Fatalf("a message that is too long: %v", err)
	}
}

func TestPipe_StuckClientsDoNotBlockOthers(t *testing.T) {
	dataRoot := t.TempDir()
	server := listen(t, dataRoot, func(context.Context, Request) Response { return Response{OK: true} })
	request := Request{Version: 1, Type: TypePing}
	var stuck []*os.File
	for range maxConnections - 1 {
		stuck = append(stuck, connect(t, dataRoot))
	}
	ctx, cancel := context.WithTimeout(t.Context(), transferTimeout-time.Second)
	defer cancel()
	if resp, err := exchange(ctx, dataRoot, request); err != nil || !resp.OK {
		t.Fatalf("beside stuck clients: %+v, %v", resp, err)
	}
	for _, conn := range stuck { // cut off, although they never sent anything
		_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("a stuck client: %v", err)
		}
	}

	connect(t, dataRoot)
	closed := make(chan struct{})
	go func() {
		server.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(time.Minute):
		t.Fatal("Close waits for a client that sends nothing")
	}
	if _, err := exchange(t.Context(), dataRoot, request); !errors.Is(err, errNotRunning) {
		t.Fatalf("after Close: %v", err)
	}
}

func TestPipe_CloseLetsTheCurrentRequestFinish(t *testing.T) {
	dataRoot := t.TempDir()
	started, finish := make(chan struct{}), make(chan struct{})
	server := listen(t, dataRoot, func(context.Context, Request) Response {
		close(started)
		<-finish
		return Response{OK: true, App: "9.9.9"}
	})
	answered := make(chan error, 1)
	go func() {
		resp, err := exchange(context.Background(), dataRoot, Request{Version: 1, Type: TypePing})
		if err == nil && resp.App != "9.9.9" {
			err = errors.New("wrong answer")
		}
		answered <- err
	}()
	<-started
	closed := make(chan struct{})
	go func() {
		server.Close()
		close(closed)
	}()
	<-server.stopped() // Close has begun
	close(finish)
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
	<-closed
}

// A takeover asks a server on the internet. Quit must not wait for that.
func TestPipe_CloseEndsTheContextOfARequest(t *testing.T) {
	dataRoot := t.TempDir()
	started := make(chan struct{})
	server := listen(t, dataRoot, func(ctx context.Context, _ Request) Response {
		close(started)
		<-ctx.Done()
		return Response{}
	})
	answered := make(chan error, 1)
	go func() {
		_, err := exchange(context.Background(), dataRoot, Request{Version: 1, Type: TypePing})
		answered <- err
	}()
	<-started
	server.Close()
	if err := <-answered; err != nil {
		t.Fatal(err)
	}
}

// The connection breaks after GoDownloader got the offer. An answer "not taken" could be wrong then.
func TestHost_IsNotSureAboutATakeover(t *testing.T) {
	h := hostForTest(t)
	got := make(chan Request, 1)
	listen(t, h.DataRoot, func(ctx context.Context, req Request) Response {
		got <- req
		<-ctx.Done()
		return Response{OK: true}
	})
	until := time.Now().Add(200 * time.Millisecond)
	var in, out bytes.Buffer
	if err := writeMessage(&in, json.RawMessage(takeMessage(until))); err != nil {
		t.Fatal(err)
	}
	if err := h.Run(t.Context(), []string{Origin}, &in, &out); err == nil || out.Len() != 0 {
		t.Fatalf("%v, answer %q", err, out.Bytes())
	}
	if req := <-got; req.ID != "1" || req.Size != 5 || req.Deadline().UnixMilli() != until.UnixMilli() {
		t.Fatalf("%+v", req)
	}
}

func TestPipe_OnlyForThisUser(t *testing.T) {
	dataRoot := t.TempDir()
	listen(t, dataRoot, func(context.Context, Request) Response { return Response{} })
	if second, err := Listen(dataRoot, nil); err == nil {
		second.Close()
		t.Fatal("two programs listen under the same name")
	}

	user, err := currentUser()
	if err != nil {
		t.Fatal(err)
	}
	conn := connect(t, dataRoot)
	raw := windows.Handle(conn.Fd())
	descriptor, err := windows.GetSecurityInfo(raw, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	// Only this user, with all rights. Compared as Windows writes it, which has short names for some users.
	want, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%[1]sD:P(A;;FA;;;%[1]s)", user))
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.String() != want.String() {
		t.Fatalf("access rights %s, want %s", descriptor, want)
	}

	// Another user who took the name first would be the owner.
	other, err := windows.CreateWellKnownSid(windows.WinLocalServiceSid)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkOwner(raw, other); !errors.Is(err, errNotTrusted) {
		t.Fatalf("a pipe of another user: %v", err)
	}
	if pipeName(user, dataRoot) == pipeName(other, dataRoot) || pipeName(user, dataRoot) == pipeName(user, dataRoot+"2") {
		t.Fatal("the name does not depend on user and data folder")
	}
}

// A program with low integrity runs as the same user and could take the name before GoDownloader starts. Windows labels
// what it creates; here the label is set by hand.
func TestPipe_NotFromALowIntegrityProgram(t *testing.T) {
	user, err := currentUser()
	if err != nil {
		t.Fatal(err)
	}
	for label, want := range map[string]error{"": nil, "S:(ML;;NW;;;ME)": nil, "S:(ML;;NW;;;LW)": errNotTrusted} {
		dataRoot := t.TempDir()
		descriptor, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%[1]sD:P(A;;GA;;;%[1]s)%[2]s", user, label))
		if err != nil {
			t.Fatal(err)
		}
		security := &windows.SecurityAttributes{SecurityDescriptor: descriptor}
		security.Length = uint32(unsafe.Sizeof(*security))
		name, _ := windows.UTF16PtrFromString(pipeName(user, dataRoot))
		pipe, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_TYPE_BYTE, 1, 512, 512, 0, security)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := dial(t.Context(), dataRoot)
		if conn != nil {
			conn.Close()
		}
		windows.CloseHandle(pipe)
		if !errors.Is(err, want) {
			t.Errorf("label %q: %v, want %v", label, err, want)
		}
	}
}

// stopped returns a channel that is closed once Close has begun.
func (s *Server) stopped() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = windows.WaitForSingleObject(s.stop, windows.INFINITE)
	}()
	return done
}

// A click right after GoDownloader was closed: the first start only reaches the copy that is ending.
func TestHost_StartsGoDownloader(t *testing.T) {
	h := hostForTest(t)
	starts := 0
	h.Start = func(bool) (<-chan int, error) {
		starts++
		exited := make(chan int, 1)
		if starts == 1 {
			exited <- 0
		} else {
			listen(t, h.DataRoot, func(_ context.Context, req Request) Response { return Response{OK: true, App: req.URL} })
		}
		return exited, nil
	}
	if resp := ask(t, h, Origin, addMessage); !resp.OK || resp.App != "https://example.com/a.zip" || starts != 2 {
		t.Fatalf("%+v after %d starts", resp, starts)
	}
}
