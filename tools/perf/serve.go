package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// startServer runs this program a second time as the file server, so that its work is not counted.
func startServer() (web, ftp string, stop func(), err error) {
	self, err := os.Executable()
	if err != nil {
		return "", "", nil, err
	}
	cmd := exec.Command(self, "-serve")
	in, err := cmd.StdinPipe() // it ends when this pipe closes, also when this process is killed
	if err != nil {
		return "", "", nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", nil, err
	}
	if err := cmd.Start(); err != nil {
		return "", "", nil, err
	}
	stop = func() { _ = in.Close(); _ = cmd.Wait() }
	line, err := bufio.NewReader(stdout).ReadString('\n')
	web, ftp, found := strings.Cut(strings.TrimSpace(line), " ")
	if err != nil || !found {
		stop()
		return "", "", nil, fmt.Errorf("the file server does not start: %w", err)
	}
	return web, ftp, stop, nil
}

// serveFiles answers /<size>/<name> with that many bytes, until the standard input ends. The address can ask for a server
// with problems:
//
//	each=N   N bytes per second for each connection
//	slow=1   the first connection for a file gets a fortieth of that
//	drop=N   connections break after N bytes
//	wait=D   every answer takes this long
func serveFiles() error {
	block := make([]byte, 1<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(block)
	var known sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, err := sizeIn(r.URL.Path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if wait, err := time.ParseDuration(q.Get("wait")); err == nil {
			time.Sleep(wait)
		}
		_, again := known.LoadOrStore(r.URL.Path, true)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", strconv.Quote(r.URL.Path))
		if each := number(q, "each"); each > 0 {
			if q.Has("slow") && !again {
				each /= 40
			}
			w = &slowWriter{ResponseWriter: w, each: each, drop: number(q, "drop"), began: time.Now()}
		}
		http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(repeated(block), 0, size))
	}))
	defer server.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serveFTP(c, repeated(block))
		}
	}()
	fmt.Println(server.URL, "ftp://"+l.Addr().String())
	_, err = io.Copy(io.Discard, os.Stdin)
	return err
}

func number(q url.Values, name string) int64 {
	n, _ := strconv.ParseInt(q.Get(name), 10, 64)
	return n
}

// sizeIn reads the size from /<size>/<name>.
func sizeIn(path string) (int64, error) {
	size, _, _ := strings.Cut(strings.TrimLeft(path, "/"), "/")
	return strconv.ParseInt(size, 10, 64)
}

// slowWriter sends at a fixed speed and can break the connection.
type slowWriter struct {
	http.ResponseWriter
	each, drop int64
	sent       int64
	began      time.Time
}

func (s *slowWriter) Write(b []byte) (total int, err error) {
	for len(b) > 0 {
		if s.drop > 0 && s.sent >= s.drop {
			panic(http.ErrAbortHandler)
		}
		n, err := s.ResponseWriter.Write(b[:min(len(b), 64<<10)])
		total, s.sent = total+n, s.sent+int64(n)
		if err != nil {
			return total, err
		}
		b = b[n:]
		time.Sleep(time.Until(s.began.Add(time.Duration(float64(s.sent) / float64(s.each) * float64(time.Second)))))
	}
	return total, nil
}

// serveFTP knows what GoDownloader and aria2 ask for.
func serveFTP(c net.Conn, content io.ReaderAt) {
	defer c.Close()
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(c, format+"\r\n", args...) }
	var passive net.Listener
	defer func() {
		if passive != nil {
			_ = passive.Close()
		}
	}()
	folder, from := "/", int64(0)
	file := func(name string) (int64, error) {
		if !strings.HasPrefix(name, "/") {
			name = strings.TrimSuffix(folder, "/") + "/" + name
		}
		return sizeIn(name)
	}
	say("220 Ready")
	for in := bufio.NewReader(c); ; {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		command, arg, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch command {
		case "USER":
			say("331 Password please")
		case "PASS":
			say("230 Signed in")
		case "TYPE":
			say("200 OK")
		case "PWD":
			say(`257 "%s"`, folder)
		case "CWD":
			if strings.HasPrefix(arg, "/") {
				folder = arg
			} else {
				folder = strings.TrimSuffix(folder, "/") + "/" + arg
			}
			say("250 OK")
		case "MDTM":
			say("213 20260102030405")
		case "SIZE":
			if size, err := file(arg); err == nil {
				say("213 %d", size)
			} else {
				say("550 No such file")
			}
		case "PASV", "EPSV":
			if passive != nil {
				_ = passive.Close()
			}
			if passive, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
				return
			}
			if port := passive.Addr().(*net.TCPAddr).Port; command == "EPSV" {
				say("229 Ready (|||%d|)", port)
			} else {
				say("227 Ready (127,0,0,1,%d,%d)", port>>8, port&255)
			}
		case "REST":
			from, _ = strconv.ParseInt(arg, 10, 64)
			say("350 OK")
		case "RETR":
			size, err := file(arg)
			if err != nil || passive == nil {
				say("550 No such file")
				continue
			}
			say("150 Here it is")
			if err = send(passive, io.NewSectionReader(content, from, size-from)); err != nil {
				say("426 Interrupted")
			} else {
				say("226 Done")
			}
			from = 0
		default:
			say("502 Unknown")
		}
	}
}

func send(l net.Listener, content io.Reader) error {
	c, err := l.Accept()
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(struct{ io.Writer }{c}, content, make([]byte, 256<<10))
	return errors.Join(err, c.Close())
}

// repeated is a file without an end that consists of the same block again and again.
type repeated []byte

func (b repeated) ReadAt(p []byte, at int64) (int, error) {
	for n := 0; n < len(p); {
		n += copy(p[n:], b[(at+int64(n))%int64(len(b)):])
	}
	return len(p), nil
}
