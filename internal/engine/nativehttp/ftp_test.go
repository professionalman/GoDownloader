package nativehttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// ftpServer is a small FTP server. Its fields are set before it starts, or with change.
type ftpServer struct {
	files     map[string][]byte // by the path that is asked for
	folders   []string
	modified  string            // the answer to MDTM
	login     string            // "name password"; "": only anonymous
	replies   map[string]string // other answers than usual, by command
	once      map[string]string // the same, for the first time only
	greeting  string
	most      int           // connections for commands at the same time; further ones get full
	full      string        // "" is the 421 of most servers
	pace      time.Duration // pause after every 64 KiB
	slowFirst bool          // the first transfer pauses a hundred times as long
	cut       int64         // the first transfer ends after this many bytes
	hang      bool          // transfers begin, but nothing is sent
	oneFile   bool          // the connection ends after every transfer
	twice     bool          // two replies follow a transfer that was cut short

	encryption   *tls.Config
	implicit     bool // encrypted from the start
	mustContinue bool // the data must continue the encryption of its connection

	mu                 sync.Mutex
	commands           []string
	open, peak, logins int
	sent               int64
}

func (s *ftpServer) change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// start returns the address of the server: 127.0.0.1:port.
func (s *ftpServer) start(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var open sync.WaitGroup
	t.Cleanup(func() {
		_ = l.Close()
		open.Wait() // the client has ended every connection
	})
	open.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			open.Go(func() { s.serve(c) })
		}
	})
	return l.Addr().String()
}

func (s *ftpServer) serve(raw net.Conn) {
	defer raw.Close()
	conn := raw
	if s.implicit {
		conn = tls.Server(raw, s.encryption)
	}
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(conn, format+"\r\n", args...) }
	s.mu.Lock()
	s.open++
	s.peak = max(s.peak, s.open)
	full := s.most > 0 && s.open > s.most
	s.mu.Unlock()
	defer s.change(func() { s.open-- })
	switch {
	case full && s.full == "":
		say("421 Too many connections from your address")
		return
	case s.greeting != "":
		say("%s", s.greeting)
	default:
		say("220-Welcome\r\n220-to this server\r\n 220 is not the end yet\r\n220 Ready")
	}
	in := bufio.NewReader(conn)
	var passive net.Listener
	defer func() {
		if passive != nil {
			_ = passive.Close()
		}
	}()
	var user string
	var from int64
	protect := false
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		command, arg, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		s.mu.Lock()
		s.commands = append(s.commands, strings.TrimRight(line, "\r\n"))
		reply := s.replies[command]
		if first, ok := s.once[command]; ok {
			reply = first
			delete(s.once, command)
		}
		content, found := s.files[arg]
		modified := s.modified
		s.mu.Unlock()
		if reply != "" {
			say("%s", reply)
			if strings.HasPrefix(reply, "421") {
				return
			}
			continue
		}
		switch command {
		case "AUTH":
			if s.encryption == nil {
				say("502 No encryption")
				continue
			}
			say("234 Begin")
			conn = tls.Server(raw, s.encryption)
			in.Reset(conn)
		case "PBSZ", "TYPE", "OPTS":
			say("200 OK")
		case "PROT":
			protect = arg == "P"
			say("200 OK")
		case "USER":
			user = arg
			say("331 Password please")
		case "PASS":
			if full {
				say("%s", s.full)
				return
			}
			if want := s.login; (want == "" && user != "anonymous") || (want != "" && user+" "+arg != want) {
				say("530 Login incorrect.")
				return
			}
			s.change(func() { s.logins++ })
			say("230-Hello\r\n230 Signed in")
		case "SIZE":
			if !found {
				say("550 Could not get the size")
				continue
			}
			say("213 %d", len(content))
		case "MDTM":
			if !found {
				say("550 Could not get the time")
				continue
			}
			say("213 %s", modified)
		case "CWD":
			if slices.Contains(s.folders, arg) {
				say("250 OK")
			} else {
				say("550 No such folder")
			}
		case "PASV", "EPSV":
			if passive != nil {
				_ = passive.Close()
			}
			if passive, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
				return
			}
			port := passive.Addr().(*net.TCPAddr).Port
			if command == "EPSV" {
				say("229 Entering Extended Passive Mode (|||%d|)", port)
			} else {
				say("227 Entering Passive Mode (10,1,2,3,%d,%d).", port>>8, port&255) // an address behind a router
			}
		case "REST":
			from, _ = strconv.ParseInt(arg, 10, 64)
			say("350 Restarting at %d", from)
		case "RETR":
			if !found {
				say("550 No such file")
				continue
			}
			say("150 Opening the data connection")
			data, err := passive.Accept()
			if err != nil {
				return
			}
			if protect {
				secure := tls.Server(data, s.encryption)
				if err := secure.Handshake(); err != nil || (s.mustContinue && !secure.ConnectionState().DidResume) {
					_ = data.Close()
					say("522 The encryption has to continue")
					continue
				}
				data = secure
			}
			err = s.send(raw, data, content[min(from, int64(len(content))):])
			from = 0
			_ = data.Close()
			if err != nil {
				say("426 Interrupted")
				if s.twice {
					say("226 Interrupted as you wished")
				}
			} else {
				say("226 Done")
			}
			if s.oneFile {
				return
			}
		case "QUIT":
			say("221 Bye")
			return
		default:
			say("502 Unknown")
		}
	}
}

func (s *ftpServer) send(raw, data net.Conn, content []byte) error {
	if s.hang {
		_, _ = raw.Read(make([]byte, 1)) // until the client ends the connection
		return errors.New("nothing was sent")
	}
	cut, pace := int64(0), s.pace
	s.change(func() {
		cut, s.cut = s.cut, 0
		if s.slowFirst {
			pace, s.slowFirst = 100*pace, false
		}
	})
	for len(content) > 0 {
		n := min(len(content), 64<<10)
		if cut > 0 {
			n = int(min(int64(n), cut))
		}
		k, err := data.Write(content[:n])
		s.change(func() { s.sent += int64(k) })
		if err != nil {
			return err
		}
		if cut > 0 {
			if cut -= int64(k); cut == 0 {
				return errors.New("cut")
			}
		}
		content = content[n:]
		time.Sleep(pace)
	}
	return nil
}

// count is how often commands began with prefix.
func (s *ftpServer) count(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.commands {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func ftpServerWith(content []byte) *ftpServer {
	return &ftpServer{files: map[string][]byte{"pub/file.bin": content}, folders: []string{"pub"}, modified: "20260102030405"}
}

func TestFTPDownload(t *testing.T) {
	content := randomBytes(t, 6<<20+5)
	for name, test := range map[string]struct {
		change func(s *ftpServer)
		single bool // the server cannot start in the middle of a file, or cannot prove that it is the same one
	}{
		"usual server":         {func(*ftpServer) {}, false},
		"one sign-in each":     {func(s *ftpServer) { s.oneFile = true }, false},
		"fraction of a second": {func(s *ftpServer) { s.modified += ".123" }, false},
		"no PASV":              {func(s *ftpServer) { s.replies = map[string]string{"PASV": "502 No"} }, false},
		"no EPSV":              {func(s *ftpServer) { s.replies = map[string]string{"EPSV": "500 No"} }, false},
		"no REST":              {func(s *ftpServer) { s.replies = map[string]string{"REST": "502 No"} }, true},
		"no MDTM":              {func(s *ftpServer) { s.replies = map[string]string{"MDTM": "500 No"} }, true},
		"no SIZE":              {func(s *ftpServer) { s.replies = map[string]string{"SIZE": "500 No"} }, true},
		"no SIZE, and lost":    {func(s *ftpServer) { s.replies, s.cut = map[string]string{"SIZE": "500 No"}, 1<<20 }, true},
		"no SIZE, but 550":     {func(s *ftpServer) { s.replies = map[string]string{"SIZE": "550 No"} }, true},
		"changing file":        {func(s *ftpServer) { s.modified = time.Now().UTC().Format("20060102150405") }, true},
		"path from the root": {func(s *ftpServer) {
			s.files = map[string][]byte{"/pub/file.bin": content}
		}, false},
		"two replies":     {func(s *ftpServer) { s.twice, s.slowFirst = true, true }, false},
		"connection lost": {func(s *ftpServer) { s.cut = 1 << 20 }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := ftpServerWith(content)
			s.pace = 2 * time.Millisecond
			test.change(s)
			address := s.start(t)
			e, _ := testEngine()
			st := download(t, e, multiJob("job_ftp", "ftp://"+address+"/pub/file.bin", 4), t.TempDir())
			mustComplete(t, st, content)
			if filepath.Base(st.OutputPath) != "file.bin" || st.TotalBytes != int64(len(content)) {
				t.Errorf("%+v", st)
			}
			if single := s.peak == 1; single != test.single {
				t.Errorf("%d connections at the same time", s.peak)
			}
			if s.count("USER anonymous") != s.logins || s.count("PASS anonymous@") != s.logins {
				t.Errorf("sign-ins: %q", s.commands)
			}
		})
	}
}

// Signing in takes several round trips, so a connection is used again for the next part.
func TestFTPConnectionIsUsedAgain(t *testing.T) {
	t.Parallel()
	content := randomBytes(t, 4<<20)
	s := ftpServerWith(content)
	s.pace, s.slowFirst = 2*time.Millisecond, true // the second one takes over what the first one does not reach
	address := s.start(t)
	e, _ := testEngine()
	mustComplete(t, download(t, e, multiJob("job_ftp_again", "ftp://"+address+"/pub/file.bin", 2), t.TempDir()), content)
	if s.logins != 2 || s.count("RETR") < 3 {
		t.Errorf("%d sign-ins for %d parts", s.logins, s.count("RETR"))
	}
	if s.sent > int64(len(content))*3/2 {
		t.Errorf("%d bytes were sent for %d", s.sent, len(content))
	}
	if s.count("QUIT") == 0 {
		t.Error("the connections ended without a word")
	}
}

// After a part that was cut short, some servers reply twice. The second reply must not be taken for the next answer.
func TestFTPPartsOneAfterAnother(t *testing.T) {
	content := randomBytes(t, 12<<20)
	s := ftpServerWith(content)
	s.twice = true
	address := s.start(t)
	settings, err := newRequestSettings(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer settings.close()
	for i := range 4 {
		part := content[i<<20 : (i+1)<<20]
		resp, err := settings.doGet(context.Background(), "ftp://"+address+"/pub/file.bin", "", fmt.Sprintf("bytes=%d-%d", i<<20, (i+1)<<20-1), "")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(resp.Body); resp.StatusCode != http.StatusPartialContent || err != nil || !bytes.Equal(got, part) {
			t.Fatalf("part %d: %s, %d bytes, %v", i, resp.Status, len(got), err)
		}
		_ = resp.Body.Close()
	}
}

func TestFTPEmptyFile(t *testing.T) {
	address := ftpServerWith([]byte{}).start(t)
	e, _ := testEngine()
	mustComplete(t, download(t, e, multiJob("job_ftp_empty", "ftp://"+address+"/pub/file.bin", 4), t.TempDir()), []byte{})
}

func TestFTPPauseAndResume(t *testing.T) {
	for name, connections := range map[string]int{"one connection": 1, "four connections": 4} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 8<<20)
			s := ftpServerWith(content)
			s.pace = 4 * time.Millisecond
			address := s.start(t)
			e, _ := testEngine()
			j := multiJob("job_ftp_pause", "ftp://"+address+"/pub/file.bin", connections)
			if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			waitStatus(t, e, j, func(st *job.EngineStatus) bool { return st.CompletedBytes > 2<<20 })
			if err := e.Pause(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			for range 100 {
				if s.mu.Lock(); s.open == 0 {
					s.mu.Unlock()
					break
				}
				s.mu.Unlock()
				time.Sleep(10 * time.Millisecond)
			}
			s.change(func() {
				if s.open != 0 {
					t.Errorf("%d connections are still open after a pause", s.open)
				}
				s.sent = 0
			})
			paused, _ := e.Status(context.Background(), j)
			if paused.CompletedBytes < 1<<20 {
				t.Fatalf("%+v", paused)
			}
			if err := e.Resume(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			mustComplete(t, waitStatus(t, e, j, isDone), content)
			if rest := int64(len(content)) - paused.CompletedBytes; s.sent > rest+rest/2+1<<20 {
				t.Errorf("%d bytes were sent for the rest of %d", s.sent, rest)
			}
		})
	}
}

// A file with another date or another size is another file.
func TestFTPFileChangesDuringAPause(t *testing.T) {
	for name, change := range map[string]func(s *ftpServer, now []byte){
		"date": func(s *ftpServer, now []byte) { s.modified = "20260303030303"; s.files["pub/file.bin"] = now },
		"size": func(s *ftpServer, now []byte) { s.files["pub/file.bin"] = now[:5<<20] },
	} {
		for _, connections := range []int{1, 4} {
			t.Run(fmt.Sprintf("%s, %d connections", name, connections), func(t *testing.T) {
				t.Parallel()
				s := ftpServerWith(randomBytes(t, 6<<20))
				s.pace = 4 * time.Millisecond
				address := s.start(t)
				e, _ := testEngine()
				j := multiJob("job_ftp_changed", "ftp://"+address+"/pub/file.bin", connections)
				if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
					t.Fatal(err)
				}
				waitStatus(t, e, j, func(st *job.EngineStatus) bool { return st.CompletedBytes > 1<<20 })
				if err := e.Pause(context.Background(), j); err != nil {
					t.Fatal(err)
				}
				s.change(func() { change(s, randomBytes(t, 6<<20)) })
				if err := e.Resume(context.Background(), j); err != nil {
					t.Fatal(err)
				}
				mustComplete(t, waitStatus(t, e, j, isDone), s.files["pub/file.bin"])
			})
		}
	}
}

func withLogin(j *job.Job, login string) {
	j.SetRuntimeNetworkPolicy(&networkpolicy.RuntimePolicy{
		Policy: networkpolicy.JobNetworkPolicy{
			HTTPHeaders:       []networkpolicy.HTTPHeader{{Name: "Authorization", Sensitive: true}},
			DirectConnections: j.NetworkPolicy.DirectConnections,
			TimeoutPolicy:     j.NetworkPolicy.TimeoutPolicy,
			Proxy:             j.NetworkPolicy.Proxy,
		},
		HeaderValues: map[string]string{"authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(login))},
	})
}

func TestFTPRefusals(t *testing.T) {
	content := []byte("some content")
	for name, test := range map[string]struct {
		change   func(s *ftpServer)
		path     string
		login    string
		problem  string // "" : works
		attempts int
	}{
		"password":            {func(s *ftpServer) { s.login = "me se:cret" }, "pub/file.bin", "me:se:cret", "", 1},
		"wrong password":      {func(s *ftpServer) { s.login = "me secret" }, "pub/file.bin", "me:other", "did not accept the user name and password (530)", 1},
		"password needed":     {func(s *ftpServer) { s.login = "me secret" }, "pub/file.bin", "", "asks for a user name and password (530)", 1},
		"no password asked":   {func(s *ftpServer) { s.replies = map[string]string{"USER": "230 Come in"} }, "pub/file.bin", "", "", 1},
		"missing file":        {func(*ftpServer) {}, "pub/other.bin", "", "did not find the file, or it does not allow to download it (550)", 1},
		"folder":              {func(*ftpServer) {}, "pub", "", "leads to a folder", 1},
		"folder with a slash": {func(*ftpServer) {}, "pub/", "", "leads to a folder", 0},
		"second command":      {func(*ftpServer) {}, "pub/file.bin%0d%0aDELE%20x", "", "not a valid FTP address", 0},
		"busy for a moment": {func(s *ftpServer) {
			s.once = map[string]string{"PASS": "530 Sorry, the maximum number of clients (5) are already connected."}
		}, "pub/file.bin", "", "", 2},
		"busy for a moment, in two lines": {func(s *ftpServer) {
			s.once = map[string]string{"PASS": "530-Too many users\r\n530 Sign-in failed"}
		}, "pub/file.bin", "", "", 2},
		"wrong password, other code": {func(s *ftpServer) {
			s.replies = map[string]string{"PASS": "430 Invalid user name or password"}
		}, "pub/file.bin", "me:other", "did not accept the user name and password (430)", 1},
		"encryption needed": {func(s *ftpServer) {
			s.replies = map[string]string{"USER": "530 Non-anonymous sessions must use encryption."}
		}, "pub/file.bin", "me:secret", "allows only encrypted connections (530)", 1},
		"busy file":              {func(s *ftpServer) { s.once = map[string]string{"RETR": "450 File busy"} }, "pub/file.bin", "", "", 2},
		"always busy":            {func(s *ftpServer) { s.greeting = "421 Too many users" }, "pub/file.bin", "", "busy or allows no more connections (421)", 5},
		"no data connection":     {func(s *ftpServer) { s.replies = map[string]string{"PASV": "425 No", "EPSV": "522 No"} }, "pub/file.bin", "", "did not open a connection for the data (522)", 5},
		"closed port":            {func(s *ftpServer) { s.replies = map[string]string{"PASV": "227 (1,1,1,1,0,1)"} }, "pub/file.bin", "", "A firewall may block it", 5},
		"another kind of server": {func(s *ftpServer) { s.greeting = "SSH-2.0-OpenSSH_9.9" }, "pub/file.bin", "", "does not answer like an FTP server", 1},
		"refused":                {func(s *ftpServer) { s.greeting = "554 Go away" }, "pub/file.bin", "", "refused the connection (554)", 1},
		"endless greeting":       {func(s *ftpServer) { s.greeting = strings.Repeat("220-more\r\n", 200_000) }, "pub/file.bin", "", "does not answer like an FTP server", 1},
		"endless line":           {func(s *ftpServer) { s.greeting = "220-" + strings.Repeat("x", 100_000) }, "pub/file.bin", "", "does not answer like an FTP server", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := ftpServerWith(content)
			test.change(s)
			address := s.start(t)
			e, _ := testEngine()
			e.defaultRetryWait = time.Millisecond
			j := multiJob("job_ftp_refused", "ftp://"+address+"/"+test.path, 2)
			if test.login != "" {
				withLogin(j, test.login)
			}
			st := download(t, e, j, t.TempDir())
			if test.problem == "" {
				mustComplete(t, st, content)
			} else if st.Status != job.StatusFailed || !strings.Contains(st.Error, test.problem) {
				t.Fatalf("%+v", st)
			}
			if attempts := max(s.count("USER"), s.peak); attempts != test.attempts && test.attempts < 5 {
				t.Errorf("%d attempts: %q", attempts, s.commands)
			}
			if s.count("DELE") > 0 {
				t.Error("the link could send a command")
			}
		})
	}
}

// Many servers allow two or three connections. The download uses those it gets.
func TestFTPServerThatRefusesFurtherConnections(t *testing.T) {
	for name, full := range map[string]string{"at the door": "", "at the sign-in": "530 Too many connections"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			content := randomBytes(t, 8<<20)
			s := ftpServerWith(content)
			s.most, s.full, s.pace = 2, full, 4*time.Millisecond
			address := s.start(t)
			e, _ := testEngine()
			mustComplete(t, download(t, e, multiJob("job_ftp_few", "ftp://"+address+"/pub/file.bin", 6), t.TempDir()), content)
			if s.logins != 2 {
				t.Errorf("%d connections were used", s.logins)
			}
		})
	}
}

func TestFTPServerThatSaysNothing(t *testing.T) {
	content := []byte("some content")
	for name, change := range map[string]func(s *ftpServer){
		"no greeting": func(s *ftpServer) { s.implicit, s.encryption = true, &tls.Config{} }, // waits for the client
		"no data":     func(s *ftpServer) { s.hang = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := ftpServerWith(content)
			change(s)
			address := s.start(t)
			e, _ := testEngine()
			e.defaultMaxAttempts = 1
			j := testJob("job_ftp_silent", "ftp://"+address+"/pub/file.bin")
			j.NetworkPolicy.TimeoutPolicy.RequestTimeoutSeconds = 1
			if st := download(t, e, j, t.TempDir()); st.Status != job.StatusFailed || (!strings.Contains(st.Error, "timed out") && !strings.Contains(st.Error, "stalled")) {
				t.Fatalf("%+v", st)
			}
		})
	}
}

func TestFTPCancelEndsTheConnectionsAtOnce(t *testing.T) {
	s := ftpServerWith(randomBytes(t, 8<<20))
	s.pace = 20 * time.Millisecond
	address := s.start(t) // its cleanup waits for the connections
	e, _ := testEngine()
	j := multiJob("job_ftp_cancel", "ftp://"+address+"/pub/file.bin", 4)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(st *job.EngineStatus) bool { return st.CompletedBytes > 1<<20 })
	began := time.Now()
	if err := e.Cancel(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("cancel took %s", took)
	}
}

func TestFTPNames(t *testing.T) {
	for link, want := range map[string]struct{ path, name string }{
		"/pub/setup.exe;type=i":       {"pub/setup.exe", "setup.exe"},
		"/%2Fpub/a%20b.zip":           {"/pub/a b.zip", "a b.zip"},
		"//srv/c.zip":                 {"/srv/c.zip", "c.zip"},
		"/b%C3%BCcher/%C3%BCbung.pdf": {"bücher/übung.pdf", "übung.pdf"},
		"/old/%FCbung.pdf":            {"old/\xfcbung.pdf", "übung.pdf"},
		"/notes.txt?x=1#part":         {"notes.txt", "notes.txt"},
	} {
		t.Run(want.name+link, func(t *testing.T) {
			content := []byte("content of " + want.name)
			s := &ftpServer{files: map[string][]byte{want.path: content}, modified: "20260102030405"}
			address := s.start(t)
			e, _ := testEngine()
			st := download(t, e, testJob("job_ftp_name", "ftp://"+address+link), t.TempDir())
			mustComplete(t, st, content)
			if filepath.Base(st.OutputPath) != want.name {
				t.Errorf("name %q", filepath.Base(st.OutputPath))
			}
			if told := s.count("OPTS UTF8 ON") == 1; told != strings.Contains(want.path, "ü") {
				t.Errorf("UTF-8 announced: %v", told)
			}
		})
	}
}

// A web page can send a download on to an FTP server. What was meant for the web server stays there.
func TestRedirectToFTP(t *testing.T) {
	content := randomBytes(t, 3<<20)
	s := ftpServerWith(content)
	address := s.start(t)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://"+address+"/pub/file.bin", http.StatusFound)
	}))
	defer web.Close()
	e, _ := testEngine()
	j := multiJob("job_ftp_redirect", web.URL+"/get?id=1", 2)
	withLogin(j, "me:secret")
	st := download(t, e, j, t.TempDir())
	mustComplete(t, st, content)
	if filepath.Base(st.OutputPath) != "file.bin" || s.count("USER me") > 0 {
		t.Fatalf("%+v, %q", st, s.commands)
	}
}

// trustedFTPS returns the encryption of a server whose certificate the engine trusts.
func trustedFTPS(t *testing.T, newest uint16) *tls.Config {
	t.Helper()
	web := httptest.NewUnstartedServer(nil)
	web.Config.ErrorLog = log.New(io.Discard, "", 0)
	web.StartTLS()
	t.Cleanup(web.Close)
	roots := x509.NewCertPool()
	roots.AddCert(web.Certificate())
	old := ftpTLS
	ftpTLS = &tls.Config{RootCAs: roots}
	t.Cleanup(func() { ftpTLS = old })
	return &tls.Config{Certificates: web.TLS.Certificates, MaxVersion: newest}
}

func TestFTPEncrypted(t *testing.T) {
	content := randomBytes(t, 6<<20)
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		for _, implicit := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, from the start %v", tls.VersionName(version), implicit), func(t *testing.T) {
				s := ftpServerWith(content)
				s.encryption, s.implicit, s.mustContinue = trustedFTPS(t, version), implicit, true
				s.pace = 2 * time.Millisecond
				address := s.start(t)
				e, _ := testEngine()
				mustComplete(t, download(t, e, multiJob("job_ftps", "ftps://"+address+"/pub/file.bin", 4), t.TempDir()), content)
				if s.peak < 2 || s.count("PROT P") != s.logins || (s.count("AUTH TLS") == 0) != implicit {
					t.Fatalf("%q", s.commands)
				}
			})
		}
	}
}

func TestFTPEncryptionThatCannotBeTrusted(t *testing.T) {
	s := ftpServerWith([]byte("content"))
	s.encryption = trustedFTPS(t, tls.VersionTLS13)
	address := s.start(t)
	ftpTLS = &tls.Config{}
	e, _ := testEngine()
	if st := download(t, e, testJob("job_ftps_unknown", "ftps://"+address+"/pub/file.bin"), t.TempDir()); st.Status != job.StatusFailed || !strings.Contains(st.Error, "certificate is not trusted") {
		t.Fatalf("%+v", st)
	}
	if s.count("USER") > 0 {
		t.Fatal("the user name was sent without protection")
	}

	s = ftpServerWith([]byte("content")) // without encryption
	address = s.start(t)
	if st := download(t, e, testJob("job_ftps_none", "ftps://"+address+"/pub/file.bin"), t.TempDir()); st.Status != job.StatusFailed || !strings.Contains(st.Error, "does not offer an encrypted connection (502)") {
		t.Fatalf("%+v", st)
	}
	if s.count("USER") > 0 {
		t.Fatal("the user name was sent without encryption")
	}
}

func TestFTPThroughAProxy(t *testing.T) {
	content := randomBytes(t, 3<<20)
	var tunnels atomic.Int32
	refuse := atomic.Bool{}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := (&http.Request{Header: http.Header{"Authorization": r.Header["Proxy-Authorization"]}}).BasicAuth()
		switch {
		case r.Method != http.MethodConnect || refuse.Load():
			w.WriteHeader(http.StatusForbidden)
			return
		case user != "me" || password != "secret":
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		_, port, _ := net.SplitHostPort(r.Host)
		target, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", port)) // the proxy knows where files.example is
		if err != nil || !strings.HasPrefix(r.Host, "files.example:") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		tunnels.Add(1)
		client, buffered, _ := w.(http.Hijacker).Hijack()
		_, _ = io.WriteString(client, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(target, buffered); _ = target.Close() }()
		_, _ = io.Copy(client, target)
		_ = client.Close()
	}))
	defer web.Close()
	proxy, _ := url.Parse(web.URL)
	port, _ := strconv.Atoi(proxy.Port())

	s := ftpServerWith(content)
	address := s.start(t)
	_, ftpPort, _ := net.SplitHostPort(address)
	try := func(password string) *job.EngineStatus {
		e, _ := testEngine()
		e.defaultRetryWait = time.Millisecond
		j := multiJob("job_ftp_proxy", "ftp://files.example:"+ftpPort+"/pub/file.bin", 2)
		j.SetRuntimeNetworkPolicy(&networkpolicy.RuntimePolicy{
			Policy: networkpolicy.JobNetworkPolicy{
				DirectConnections: j.NetworkPolicy.DirectConnections,
				Proxy:             networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: "http", Host: proxy.Hostname(), Port: port, Username: "me"},
			},
			ProxyPassword: password,
		})
		return download(t, e, j, t.TempDir())
	}
	mustComplete(t, try("secret"), content)
	// One tunnel for the commands and one for each transfer. A second connection may have come too late to be used.
	if n := int(tunnels.Load()); n < 2 || n < s.logins+s.count("RETR") {
		t.Errorf("%d tunnels", n)
	}
	if st := try("other"); st.Status != job.StatusFailed || !strings.Contains(st.Error, "The proxy asks for a user name and password (407)") {
		t.Errorf("%+v", st)
	}
	refuse.Store(true)
	if st := try("secret"); st.Status != job.StatusFailed || !strings.Contains(st.Error, "Many proxies allow only web addresses") {
		t.Errorf("%+v", st)
	}
}
