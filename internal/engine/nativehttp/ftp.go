package nativehttp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"downloader/internal/proxydial"
)

// FTP. ftpTransport answers requests for ftp:// and ftps:// addresses like a web server would: a GET, also one for a range,
// becomes FTP commands, and the data becomes a response. So several connections, continuing, limits and retries work as
// for web links. What a response cannot say comes back as a transferError.

const (
	ftpPort  = "21"
	ftpsPort = "990" // encrypted from the start; on port 21 the client asks for encryption

	// ftpReadyWait is how long a server may take to be ready for the next command after it was told to stop sending.
	ftpReadyWait = 2 * time.Second
	maxFTPLine   = 64 << 10
	maxFTPReply  = 1 << 20 // some servers greet with a long text
)

// ftpTLS is what encrypted connections start from. Tests replace it.
var ftpTLS = &tls.Config{MinVersion: tls.VersionTLS12}

func isFTP(u *url.URL) bool { return u.Scheme == "ftp" || u.Scheme == "ftps" }

// ftpTransport is the http.RoundTripper for FTP of one transfer.
type ftpTransport struct {
	dial        proxydial.Dialer                      // connects without a proxy
	proxy       func(*http.Request) (*url.URL, error) // nil: no proxy
	connectTime time.Duration                         // for a new connection
	replyTime   time.Duration                         // for a reply

	mu sync.Mutex
	// idle holds connections that are signed in and ready. Signing in takes several round trips, and a server that allows
	// few connections may still count one that has just ended.
	idle   []*ftpConn
	closed bool
}

// RoundTrip answers req with 200 (the whole file), 206 (a range of it) or 416.
func (f *ftpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	path, err := ftpPath(req.URL)
	if err != nil {
		return nil, err
	}
	for {
		c := f.takeIdle(req)
		if c == nil {
			if c, err = f.signIn(req); err != nil {
				return nil, cancelledOr(ctx, err)
			}
		}
		resp, err := c.answer(req, path)
		if err == nil {
			return resp, nil
		}
		c.close()
		if c.silent && ctx.Err() == nil {
			continue // the server had ended the connection while it was not needed
		}
		return nil, cancelledOr(ctx, err)
	}
}

func cancelledOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// takeIdle returns a connection that is ready for req, or nil.
func (f *ftpTransport) takeIdle(req *http.Request) *ftpConn {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.idle {
		if c.owner == ftpOwner(req) {
			f.idle = append(f.idle[:i], f.idle[i+1:]...)
			c.silent = true
			c.endWith(req.Context())
			return c
		}
	}
	return nil
}

// release keeps c for the next request.
func (f *ftpTransport) release(c *ftpConn) {
	if !c.stopEnding() {
		c.end() // the request was cancelled
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		c.end()
		return
	}
	f.idle = append(f.idle, c)
}

func (f *ftpTransport) close() {
	f.mu.Lock()
	idle := f.idle
	f.idle, f.closed = nil, true
	f.mu.Unlock()
	for _, c := range idle {
		_ = c.conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = io.WriteString(c.conn, "QUIT\r\n")
		c.end()
	}
}

func (f *ftpTransport) connect(ctx context.Context, proxy *url.URL, address string) (net.Conn, error) {
	if proxy == nil {
		return f.dial(ctx, "tcp", address)
	}
	ctx, cancel := context.WithTimeout(ctx, f.connectTime)
	defer cancel()
	conn, err := proxydial.Dial(ctx, proxy, address, f.dial)
	if errors.Is(err, proxydial.ErrRefused) {
		return nil, retryable("The proxy did not connect to the FTP server. Many proxies allow only web addresses.", err)
	}
	return conn, err
}

// signIn opens a connection for the server and the user of req.
func (f *ftpTransport) signIn(req *http.Request) (*ftpConn, error) {
	var proxy *url.URL
	if f.proxy != nil {
		var err error
		if proxy, err = f.proxy(req); err != nil {
			return nil, err
		}
	}
	port := req.URL.Port()
	encrypted := req.URL.Scheme == "ftps"
	switch {
	case port != "":
	case encrypted:
		port = ftpsPort
	default:
		port = ftpPort
	}
	c, err := f.open(req, proxy, port, encrypted, port == ftpPort)
	var plain tls.RecordHeaderError
	if errors.As(err, &plain) && plain.RecordHeader[0] >= '1' && plain.RecordHeader[0] <= '5' {
		// The server answered without encryption, so this is a port where the client has to ask for it.
		c, err = f.open(req, proxy, port, encrypted, true)
	}
	return c, err
}

func (f *ftpTransport) open(req *http.Request, proxy *url.URL, port string, encrypted, askFor bool) (*ftpConn, error) {
	host := req.URL.Hostname()
	raw, err := f.connect(req.Context(), proxy, net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	c := &ftpConn{f: f, owner: ftpOwner(req), raw: raw, conn: raw, r: bufio.NewReaderSize(raw, maxFTPLine), proxy: proxy, host: host, extended: true}
	if proxy == nil {
		// The name can belong to several servers, and the file comes from the one that was asked.
		if address, ok := raw.RemoteAddr().(*net.TCPAddr); ok {
			c.host = (&net.IPAddr{IP: address.IP, Zone: address.Zone}).String()
			c.extended = address.IP.To4() == nil
		}
	}
	c.endWith(req.Context())
	if err := c.signIn(req, encrypted, askFor); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

// ftpOwner names the server and the user a connection is good for.
func ftpOwner(req *http.Request) string {
	return req.URL.Scheme + "://" + strings.ToLower(req.URL.Host) + " " + req.Header.Get("Authorization")
}

// ftpConn is a connection for commands. It serves one request at a time.
type ftpConn struct {
	f        *ftpTransport
	owner    string
	raw      net.Conn
	conn     net.Conn // raw, or the encryption on top of it
	r        *bufio.Reader
	proxy    *url.URL
	host     string      // where the data comes from
	extended bool        // EPSV instead of PASV: it also works with IPv6
	tls      *tls.Config // nil: not encrypted
	utf8     bool        // the server was told that names are UTF-8
	silent   bool        // taken from idle and no reply since

	stopEnding func() bool

	mu    sync.Mutex
	data  net.Conn
	ended bool
}

// endWith ends the connection when ctx ends.
func (c *ftpConn) endWith(ctx context.Context) { c.stopEnding = context.AfterFunc(ctx, c.end) }

// end closes everything at once. It may be called at any time.
func (c *ftpConn) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	_ = c.raw.Close()
	if c.data != nil {
		_ = c.data.Close()
	}
}

func (c *ftpConn) close() {
	c.stopEnding()
	c.end()
}

type ftpReply struct {
	code int
	text string // of the last line
	all  string // the beginning of the whole text
}

var ftpCode = regexp.MustCompile(`^[1-5]\d\d(?:[ -]|$)`)

func (r ftpReply) temporary() bool { return r.code/100 == 4 }

var (
	errFTPClosed  = retryable("The server closed the connection.", nil)
	errNotFTP     = permanent("The server does not answer like an FTP server.", nil)
	errFTPFolder  = permanent("This link leads to a folder, not to a file.", nil)
	errFTPAddress = permanent("The link is not a valid FTP address.", nil)
)

// reply reads one reply, which can have several lines: "220-Welcome" … "220 Ready".
func (c *ftpConn) reply() (ftpReply, error) {
	first, all := "", ""
	for read := 0; read < maxFTPReply; {
		line, err := c.r.ReadSlice('\n')
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			return ftpReply{}, errNotFTP
		case errors.Is(err, io.EOF):
			return ftpReply{}, errFTPClosed
		case err != nil:
			return ftpReply{}, err
		}
		read += len(line)
		text := strings.TrimRight(string(line), "\r\n")
		if first == "" {
			if !ftpCode.MatchString(text) {
				return ftpReply{}, errNotFTP
			}
			first = text[:3]
		}
		if len(all) < 4<<10 {
			all += text + "\n"
		}
		if !strings.HasPrefix(text, first) || (len(text) > 3 && text[3] != ' ') {
			continue
		}
		c.silent = false
		code, _ := strconv.Atoi(first)
		return ftpReply{code, strings.TrimSpace(text[3:]), all}, nil
	}
	return ftpReply{}, errNotFTP
}

// ask sends a command and returns the reply. The server can end the connection with any reply.
func (c *ftpConn) ask(command string) (ftpReply, error) {
	if err := c.conn.SetDeadline(time.Now().Add(c.f.replyTime)); err != nil {
		return ftpReply{}, err
	}
	silent := c.silent
	if _, err := io.WriteString(c.conn, command+"\r\n"); err != nil {
		return ftpReply{}, err
	}
	r, err := c.reply()
	if err == nil && r.code == 421 {
		c.silent = silent
		return r, errFTPBusy(r)
	}
	return r, err
}

func errFTPBusy(r ftpReply) error {
	return retryable(fmt.Sprintf("The server is busy or allows no more connections (%d).", r.code), nil)
}

func (c *ftpConn) encrypt() error {
	conn := tls.Client(c.raw, c.tls)
	if err := conn.SetDeadline(time.Now().Add(c.f.connectTime)); err != nil {
		return err
	}
	if err := conn.Handshake(); err != nil {
		return err
	}
	c.conn = conn
	c.r.Reset(conn) // what came before was not protected
	return nil
}

// signIn prepares a new connection. askFor is for a server that starts without encryption.
func (c *ftpConn) signIn(req *http.Request, encrypted, askFor bool) error {
	if encrypted {
		c.tls = ftpTLS.Clone()
		c.tls.ServerName = req.URL.Hostname()
		// Many servers accept a connection for data only when it continues the encryption of this one.
		c.tls.ClientSessionCache = tls.NewLRUClientSessionCache(1)
		if !askFor {
			if err := c.encrypt(); err != nil {
				return err
			}
		}
	}
	if err := c.conn.SetDeadline(time.Now().Add(c.f.replyTime)); err != nil {
		return err
	}
	r, err := c.reply()
	for err == nil && r.code == 120 { // "ready in some minutes"
		r, err = c.reply()
	}
	switch {
	case err != nil:
		return err
	case r.temporary():
		return errFTPBusy(r)
	case r.code != 220:
		return permanent(fmt.Sprintf("The server refused the connection (%d).", r.code), nil)
	}
	if encrypted && askFor {
		if r, err = c.ask("AUTH TLS"); err != nil {
			return err
		}
		if r.code != 234 {
			return permanent(fmt.Sprintf("The server does not offer an encrypted connection (%d).", r.code), nil)
		}
		if err := c.encrypt(); err != nil {
			return err
		}
	}

	user, password, known := req.BasicAuth()
	if !known {
		user = "anonymous"
	}
	if password == "" && strings.EqualFold(user, "anonymous") {
		password = "anonymous@"
	}
	if strings.ContainsAny(user+password, "\r\n\x00") {
		return errFTPAddress
	}
	if r, err = c.ask("USER " + user); err == nil && r.code == 331 {
		r, err = c.ask("PASS " + password)
	}
	switch {
	case err != nil:
		return err
	case r.code/100 == 2:
	case (r.temporary() && r.code != 430) || ftpFull.MatchString(r.all):
		return errFTPBusy(r)
	case !encrypted && ftpNeedsTLS.MatchString(r.all):
		return permanent(fmt.Sprintf("The server allows only encrypted connections (%d). Begin the link with ftps://server:21/ instead.", r.code), nil)
	case known:
		return permanent(fmt.Sprintf("The server did not accept the user name and password (%d).", r.code), nil)
	default:
		return permanent(fmt.Sprintf("The server asks for a user name and password (%d). Add them to the link: ftp://name:password@server/file", r.code), nil)
	}

	commands := []string{"TYPE I"}
	if encrypted {
		commands = []string{"PBSZ 0", "PROT P", "TYPE I"}
	}
	for _, command := range commands {
		if r, err = c.ask(command); err != nil {
			return err
		}
		if r.code/100 != 2 {
			return permanent(fmt.Sprintf("The server refused a command that is needed (%s: %d).", command, r.code), nil)
		}
	}
	return nil
}

var (
	// ftpFull matches what servers say when they refuse a user only because too many are connected.
	ftpFull     = regexp.MustCompile(`(?i)too many|maximum|\blimit|already connected|connections`)
	ftpNeedsTLS = regexp.MustCompile(`(?i)\b(ssl|tls|encrypt)`)
)

var ftpTypeSuffix = regexp.MustCompile(`(?i);type=[aid]$`)

// ftpPath returns the path of the file an FTP address names. It is meant from the folder the user starts in (RFC 1738).
func ftpPath(u *url.URL) (string, error) {
	path := ftpTypeSuffix.ReplaceAllString(strings.TrimPrefix(u.Path, "/"), "")
	switch {
	case u.Hostname() == "", strings.ContainsAny(path, "\r\n\x00"): // a line break would begin a second command
		return "", errFTPAddress
	case path == "" || strings.HasSuffix(path, "/"):
		return "", errFTPFolder
	}
	return path, nil
}

// answer fetches the file, or the range of it that req asks for.
func (c *ftpConn) answer(req *http.Request, path string) (*http.Response, error) {
	idle := c.silent
	if !c.utf8 && !isASCII(path) && utf8.ValidString(path) {
		c.utf8 = true
		if _, err := c.ask("OPTS UTF8 ON"); err != nil {
			return nil, err
		}
	}
	// Some programs make links with the path from the root of the server instead of the user's folder.
	paths := []string{path}
	if !strings.HasPrefix(path, "/") {
		paths = append(paths, "/"+path)
	}
	size := int64(unknownLength)
	for _, p := range paths {
		r, err := c.ask("SIZE " + p)
		if err != nil {
			return nil, err
		}
		if r.code < 400 && r.code != 213 {
			c.silent = idle // a late second reply to the transfer before: what follows would belong to the wrong command
			return nil, errFTPClosed
		}
		if r.code == 213 {
			if n, err := strconv.ParseInt(r.text, 10, 64); err == nil && n >= 0 {
				size = n
			}
			paths = []string{p}
		}
		if r.code != 550 {
			break
		}
	}

	h := http.Header{}
	r, err := c.ask("MDTM " + paths[0])
	if err != nil {
		return nil, err
	}
	if r.code == 213 && len(r.text) >= 14 {
		if modified, err := time.Parse("20060102150405", r.text[:14]); err == nil {
			h.Set("Last-Modified", modified.Format(http.TimeFormat))
			if now := time.Now(); now.Sub(modified).Abs() < time.Minute {
				h.Set("Date", now.UTC().Format(http.TimeFormat)) // the file is changing right now: see lastModified
			}
		}
	}

	from, to, ranged := ftpRange(req.Header, h.Get("Last-Modified"), size)
	if ranged && from >= size {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		c.f.release(c)
		return ftpResponse(req, http.StatusRequestedRangeNotSatisfiable, h, 0, http.NoBody), nil
	}

	for i, p := range paths {
		raw, err := c.openData(req.Context())
		if err != nil {
			return nil, err
		}
		// "REST 0" changes nothing, but shows whether the server could start somewhere else.
		if r, err = c.ask(fmt.Sprintf("REST %d", from)); err != nil {
			return nil, err
		}
		canStart := r.code == 350
		if ranged && !canStart {
			from, to, ranged = 0, size-1, false
		}
		if r, err = c.ask("RETR " + p); err != nil {
			return nil, err
		}
		if r.code/100 > 2 {
			if r.code == 550 && i+1 < len(paths) {
				c.closeData()
				continue
			}
			return nil, c.refused(r, paths)
		}
		body := &ftpBody{c: c, data: raw, left: unknownLength, replied: r.code/100 == 2}
		if c.tls != nil {
			data := tls.Client(raw, c.tls)
			if err := data.SetDeadline(time.Now().Add(c.f.connectTime)); err != nil {
				return nil, err
			}
			if err := data.Handshake(); err != nil {
				return nil, err
			}
			_ = data.SetDeadline(time.Time{})
			body.data = data
		}
		length, status := size, http.StatusOK
		h.Set("Accept-Ranges", "none")
		if size >= 0 {
			if canStart {
				h.Set("Accept-Ranges", "bytes")
			}
			if ranged {
				length, status = to-from+1, http.StatusPartialContent
				h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, size))
			}
			body.left = length
		}
		return ftpResponse(req, status, h, length, body), nil
	}
	return nil, errNotFTP // not reached: the last path returns
}

func ftpResponse(req *http.Request, status int, h http.Header, length int64, body io.ReadCloser) *http.Response {
	return &http.Response{
		Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), StatusCode: status,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: h, ContentLength: length, Body: body, Request: req,
	}
}

// ftpRange returns the range that is asked for. It is used only when the file is still the one the client knows.
func ftpRange(asked http.Header, modified string, size int64) (from, to int64, ok bool) {
	to = size - 1
	first, last, found := strings.Cut(strings.TrimPrefix(asked.Get("Range"), "bytes="), "-")
	if !found || size < 0 || (asked.Get("If-Range") != "" && asked.Get("If-Range") != modified) {
		return 0, to, false
	}
	from, err := strconv.ParseInt(first, 10, 64)
	if err != nil || from < 0 {
		return 0, to, false
	}
	if last != "" {
		end, err := strconv.ParseInt(last, 10, 64)
		if err != nil || end < from {
			return 0, to, false
		}
		to = min(to, end)
	}
	return from, to, true
}

// refused explains why the server does not send the file.
func (c *ftpConn) refused(r ftpReply, paths []string) error {
	if r.temporary() {
		return retryable(fmt.Sprintf("The server cannot send the file at the moment (%d).", r.code), nil)
	}
	for _, p := range paths {
		if folder, err := c.ask("CWD " + p); err == nil && folder.code/100 == 2 {
			return errFTPFolder
		}
	}
	return permanent(fmt.Sprintf("The server did not find the file, or it does not allow to download it (%d).", r.code), nil)
}

var (
	pasvAddress = regexp.MustCompile(`\d+,\d+,\d+,\d+,(\d+),(\d+)`)
	epsvPort    = regexp.MustCompile(`\(\D{3}(\d+)\D\)`)
)

// openData opens the connection for the data of the next transfer. Only the port is taken from the server: an address
// could lead anywhere, and behind a router it is often wrong.
func (c *ftpConn) openData(ctx context.Context) (net.Conn, error) {
	var r ftpReply
	for range 2 {
		command := "PASV"
		if c.extended {
			command = "EPSV"
		}
		var err error
		if r, err = c.ask(command); err != nil {
			return nil, err
		}
		port := 0
		if m := epsvPort.FindStringSubmatch(r.text); r.code == 229 && m != nil {
			port, _ = strconv.Atoi(m[1])
		} else if m := pasvAddress.FindStringSubmatch(r.text); r.code == 227 && m != nil {
			high, _ := strconv.Atoi(m[1])
			low, _ := strconv.Atoi(m[2])
			port = high<<8 | low
		}
		if port < 1 || port > 65535 {
			c.extended = !c.extended
			continue
		}
		conn, err := c.f.connect(ctx, c.proxy, net.JoinHostPort(c.host, strconv.Itoa(port)))
		if err != nil {
			var known *transferError
			if errors.As(err, &known) {
				return nil, err
			}
			return nil, retryable("The connection for the data of the FTP server could not be opened. A firewall may block it.", err)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.data = conn
		if c.ended {
			_ = conn.Close()
			return nil, net.ErrClosed
		}
		return conn, nil
	}
	return nil, retryable(fmt.Sprintf("The server did not open a connection for the data (%d).", r.code), nil)
}

func (c *ftpConn) closeData() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data != nil {
		_ = c.data.Close()
		c.data = nil
	}
}

// ftpBody is the file, or a range of it, as the server sends it.
type ftpBody struct {
	c       *ftpConn
	data    net.Conn
	left    int64 // bytes still to come; unknownLength: the server ends the data
	replied bool  // the reply that follows the data was read

	reading sync.Mutex
	closing sync.Once
	closed  bool
}

func (b *ftpBody) Read(p []byte) (int, error) {
	b.reading.Lock()
	defer b.reading.Unlock()
	switch {
	case b.closed:
		return 0, http.ErrBodyReadAfterClose
	case b.left == 0:
		return 0, io.EOF
	case b.left > 0 && int64(len(p)) > b.left:
		p = p[:b.left] // the server goes on to the end of the file
	}
	n, err := b.data.Read(p)
	if b.left > 0 {
		b.left -= int64(n)
		if b.left > 0 && errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return n, err
	}
	if !b.replied && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		// Only the reply tells whether this was the whole file.
		err = io.EOF
		_ = b.c.conn.SetDeadline(time.Now().Add(b.c.f.replyTime))
		r, replyErr := b.c.reply()
		if b.replied = replyErr == nil; !b.replied || r.code/100 != 2 {
			err = io.ErrUnexpectedEOF
		}
	}
	return n, err
}

// Close ends the transfer. The connection is kept when the server is ready for the next one.
func (b *ftpBody) Close() error {
	b.closing.Do(func() {
		if !b.reading.TryLock() {
			b.c.close() // called because the server stopped sending
			return
		}
		defer b.reading.Unlock()
		b.closed = true
		_ = b.data.Close()
		b.c.closeData()
		if b.replied || b.c.ready() {
			b.c.f.release(b.c)
		} else {
			b.c.close()
		}
	})
	return nil
}

// ready waits for the reply that follows the data, also when they were not read to the end.
func (c *ftpConn) ready() bool {
	_ = c.conn.SetDeadline(time.Now().Add(min(ftpReadyWait, c.f.replyTime)))
	r, err := c.reply()
	return err == nil && r.code/100 != 1 && r.code != 421
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
