package browserhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	maxConnections = 4
	// The host sends its request at once and reads the answer at once. Whoever takes longer is cut off.
	transferTimeout = 5 * time.Second
)

// Server is the end of the pipe in the running GoDownloader.
type Server struct {
	name     string
	security *windows.SecurityAttributes
	handle   func(context.Context, Request) Response
	ctx      context.Context // ends when Close is called
	cancel   context.CancelFunc
	stop     windows.Handle // event: Close was called
	slots    chan struct{}

	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
	conns  map[*os.File]struct{}
}

// pipeName returns the name of the pipe of one user and one data folder.
func pipeName(user *windows.SID, dataRoot string) string {
	sum := sha256.Sum256([]byte(user.String() + "\x00" + strings.ToLower(filepath.Clean(dataRoot))))
	return `\\.\pipe\GoDownloader-` + hex.EncodeToString(sum[:16])
}

func currentUser() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}

// Listen receives the requests of host processes until Close. handle is called for one request per connection, for up
// to maxConnections at the same time. Its context ends when Close is called.
func Listen(dataRoot string, handle func(context.Context, Request) Response) (*Server, error) {
	user, err := currentUser()
	if err != nil {
		return nil, err
	}
	// Owner and only entry of the protected access list: this user. Windows itself keeps programs with fewer rights
	// (low integrity, app containers), such as the page processes of browsers, from writing to it.
	descriptor, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%[1]sD:P(A;;GA;;;%[1]s)", user))
	if err != nil {
		return nil, err
	}
	security := &windows.SecurityAttributes{SecurityDescriptor: descriptor}
	security.Length = uint32(unsafe.Sizeof(*security))
	s := &Server{
		name: pipeName(user, dataRoot), security: security, handle: handle,
		slots: make(chan struct{}, maxConnections), conns: map[*os.File]struct{}{},
	}
	first, err := s.newInstance(windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	if err != nil {
		return nil, fmt.Errorf("create the pipe: %w", err)
	}
	if s.stop, err = windows.CreateEvent(nil, 1, 0, nil); err != nil {
		windows.CloseHandle(first)
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.wg.Add(1)
	go s.accept(first)
	return s, nil
}

func (s *Server) newInstance(flags uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(s.name)
	if err != nil {
		return 0, err
	}
	return windows.CreateNamedPipe(name,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|flags,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		maxConnections+1, maxMessageSize, maxMessageSize, 0, s.security)
}

// accept waits for clients. One free instance exists all the time, so that nobody else can take the name.
func (s *Server) accept(instance windows.Handle) {
	defer s.wg.Done()
	for {
		if err := s.waitForClient(instance); err != nil {
			windows.CloseHandle(instance)
			if !errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
				log.Printf("browser connection: stopped: %v", err)
			}
			return
		}
		s.slots <- struct{}{} // served clients leave after a limited time, also when the server is closed
		next, err := s.newInstance(0)
		s.serve(instance)
		if err != nil {
			log.Printf("browser connection: stopped: %v", err)
			return
		}
		instance = next
	}
}

// waitForClient returns nil when a client is connected, or ERROR_OPERATION_ABORTED after Close.
func (s *Server) waitForClient(instance windows.Handle) error {
	connected, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(connected)
	overlapped := &windows.Overlapped{HEvent: connected}
	var pin runtime.Pinner // Windows writes to it while this function waits
	pin.Pin(overlapped)
	defer pin.Unpin()

	switch err := windows.ConnectNamedPipe(instance, overlapped); {
	case errors.Is(err, windows.ERROR_PIPE_CONNECTED), err == nil:
		return nil
	case errors.Is(err, windows.ERROR_NO_DATA): // connected and left again; reading from it reports the end
		return nil
	case !errors.Is(err, windows.ERROR_IO_PENDING):
		return err
	}
	event, err := windows.WaitForMultipleObjects([]windows.Handle{s.stop, connected}, false, windows.INFINITE)
	if err != nil || event == windows.WAIT_OBJECT_0 {
		_ = windows.CancelIoEx(instance, overlapped)
	}
	var n uint32
	if waitErr := windows.GetOverlappedResult(instance, overlapped, &n, true); waitErr != nil {
		return waitErr
	}
	if event == windows.WAIT_OBJECT_0 {
		return windows.ERROR_OPERATION_ABORTED
	}
	return err
}

// serve answers one client in the background.
func (s *Server) serve(instance windows.Handle) {
	conn := os.NewFile(uintptr(instance), s.name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		conn.Close()
		<-s.slots
		return
	}
	s.conns[conn] = struct{}{}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.conns, conn)
			s.mu.Unlock()
			conn.Close()
			<-s.slots
		}()
		if !s.limitRead(conn) {
			return
		}
		data, err := readMessage(conn)
		if err != nil {
			return
		}
		var resp Response
		if req, err := parseRequest(data); err != nil {
			resp = failure(err.Error())
		} else {
			resp = s.handle(s.ctx, req)
		}
		_ = conn.SetWriteDeadline(time.Now().Add(transferTimeout))
		if writeMessage(conn, resp) != nil || !s.limitRead(conn) {
			return
		}
		_, _ = conn.Read(make([]byte, 1)) // the client closes the pipe once it has the answer
	}()
}

// limitRead gives a client time to send something, unless the server is being closed.
func (s *Server) limitRead(conn *os.File) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && conn.SetReadDeadline(time.Now().Add(transferTimeout)) == nil
}

// Close ends all connections and returns when the last request that was being handled is finished.
func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for conn := range s.conns {
		_ = conn.SetReadDeadline(time.Now())
	}
	s.mu.Unlock()
	s.cancel()
	_ = windows.SetEvent(s.stop)
	s.wg.Wait()
	windows.CloseHandle(s.stop)
}

// dial connects to the running GoDownloader of this user, or returns errNotRunning.
func dial(ctx context.Context, dataRoot string) (*os.File, error) {
	user, err := currentUser()
	if err != nil {
		return nil, err
	}
	name := pipeName(user, dataRoot)
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var pipe windows.Handle
	for {
		// SECURITY_ANONYMOUS: the other end cannot act in the name of this process.
		pipe, err = windows.CreateFile(name16, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS, 0)
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	switch {
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
		return nil, errNotRunning
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return nil, errNotTrusted
	case err != nil:
		return nil, err
	}
	if err := checkOwner(pipe, user); err != nil {
		windows.CloseHandle(pipe)
		return nil, err
	}
	allowForeground(pipe)
	return os.NewFile(uintptr(pipe), name), nil
}

// mediumIntegrity is the level of ordinary programs (SECURITY_MANDATORY_MEDIUM_RID).
const mediumIntegrity = 0x2000

// checkOwner makes sure that the pipe was created by an ordinary program of this user. Others could take the name before
// GoDownloader starts, but another user cannot make this user the owner, and a program with fewer rights (low integrity)
// cannot remove the label that Windows puts on what it creates.
func checkOwner(pipe windows.Handle, user *windows.SID) error {
	descriptor, err := windows.GetSecurityInfo(pipe, windows.SE_KERNEL_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		return err
	}
	if !owner.Equals(user) {
		return errNotTrusted
	}
	labels, _, err := descriptor.SACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || err == nil && labels == nil {
		return nil // no label means medium
	}
	if err != nil {
		return err
	}
	for i := range uint32(labels.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE // a label has the same layout
		if err := windows.GetAce(labels, i, &ace); err != nil {
			return err
		}
		// Read from its text, S-1-16-<level>: SubAuthority turns an address inside Go memory into a pointer, which the race
		// detector's pointer check refuses.
		text, ok := strings.CutPrefix((*windows.SID)(unsafe.Pointer(&ace.SidStart)).String(), "S-1-16-")
		if level, err := strconv.ParseUint(text, 10, 32); !ok || err != nil || level < mediumIntegrity {
			return errNotTrusted
		}
	}
	return nil
}

var procAllowSetForegroundWindow = windows.NewLazySystemDLL("user32.dll").NewProc("AllowSetForegroundWindow")

// allowForeground lets GoDownloader bring its window to the front when it needs an answer from the user. Windows gives
// this right to a process started by the browser the user works in, which may pass it on.
func allowForeground(pipe windows.Handle) {
	var pid uint32
	if windows.GetNamedPipeServerProcessId(pipe, &pid) == nil {
		_, _, _ = procAllowSetForegroundWindow.Call(uintptr(pid))
	}
}
