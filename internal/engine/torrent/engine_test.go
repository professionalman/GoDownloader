package torrent

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lib "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

var ctx = context.Background()

// The tests stay on this PC: no DHT, and only its own address.
func local(cfg *lib.ClientConfig) {
	cfg.NoDHT, cfg.DisableIPv6 = true, true
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
}

// swarm is somebody else who has the files, and a tracker that knows them.
type swarm struct {
	file    string // the .torrent
	magnet  string
	content map[string][]byte
	seeder  *lib.Client
	asked   atomic.Int32
	stopped atomic.Int32
	mu      sync.Mutex
	peers   []string
}

func (s *swarm) announce(address string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peers = append(s.peers, address)
}

func newSwarm(t *testing.T, kind string, sizes map[string]int) *swarm {
	t.Helper()
	s := &swarm{content: map[string][]byte{}}
	root := filepath.Join(t.TempDir(), "Pictures")
	for name, size := range sizes {
		data := make([]byte, size)
		rand.Read(data)
		s.content[name] = data
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.asked.Add(1)
		if r.URL.Query().Get("event") == "stopped" {
			s.stopped.Add(1)
		}
		var compact bytes.Buffer
		s.mu.Lock()
		for _, address := range s.peers {
			host, port, _ := net.SplitHostPort(address)
			n, _ := strconv.Atoi(port)
			compact.Write(net.ParseIP(host).To4())
			compact.Write([]byte{byte(n >> 8), byte(n)})
		}
		s.mu.Unlock()
		_ = bencode.NewEncoder(w).Encode(map[string]any{"interval": 1, "peers": compact.String()})
	}))
	t.Cleanup(tracker.Close)

	info := metainfo.Info{PieceLength: 32 << 10}
	var layers map[string]string
	var err error
	if kind == "hybrid" {
		layers, err = info.BuildHybridFromFilePath(root)
	} else {
		err = info.BuildFromFilePath(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	if private := kind == "private"; private {
		info.Private = &private
	}
	raw, err := bencode.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: raw, PieceLayers: layers, Announce: tracker.URL + "/announce"}
	s.file = filepath.Join(t.TempDir(), "t.torrent")
	f, err := os.Create(s.file)
	if err != nil {
		t.Fatal(err)
	}
	if err := mi.Write(f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	magnet, err := mi.MagnetV2()
	if err != nil {
		t.Fatal(err)
	}
	s.magnet = magnet.String()

	cfg := lib.NewDefaultClientConfig()
	local(cfg)
	cfg.ListenPort, cfg.Seed, cfg.NoDefaultPortForwarding, cfg.DisableTrackers = 0, true, true, true
	cfg.DisablePEX = true // it does not look for others by itself
	cfg.DefaultStorage = nothing{}
	if s.seeder, err = (connection{}).open(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.seeder.Close() })
	spec := lib.TorrentSpecFromMetaInfo(&mi)
	all := make(inMemory, int64(info.NumPieces())*info.PieceLength)
	for _, f := range info.UpvertedFiles() {
		copy(all[f.TorrentOffset:], s.content[strings.Join(f.BestPath(), "/")])
	}
	spec.Storage = all
	seeding, _, err := s.seeder.AddTorrentSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the other side has the files", func() bool { return seeding.BytesMissing() == 0 })
	s.announce("127.0.0.1:" + strconv.Itoa(s.seeder.LocalPort()))
	return s
}

// inMemory is the complete data of a torrent.
type inMemory []byte

func (m inMemory) OpenTorrent(context.Context, *metainfo.Info, metainfo.Hash) (storage.TorrentImpl, error) {
	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl {
			return memoryPiece{bytes.NewReader(m[p.Offset():][:p.Length()])}
		},
		Close: func() error { return nil },
	}, nil
}

type memoryPiece struct{ *bytes.Reader }

func (memoryPiece) WriteAt([]byte, int64) (int, error) { return 0, os.ErrPermission }
func (memoryPiece) MarkComplete() error                { return nil }
func (memoryPiece) MarkNotComplete() error             { return nil }
func (memoryPiece) Completion() storage.Completion {
	return storage.Completion{Ok: true, Complete: true}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("did not happen: %s", what)
}

func newEngine(t *testing.T, dir string) *Engine {
	t.Helper()
	e, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	e.interval, e.adjust, e.local = 50*time.Millisecond, local, true
	t.Cleanup(e.Shutdown)
	return e
}

func direct() *networkpolicy.RuntimePolicy {
	return &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
		Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}}}
}

func through(t *testing.T, protocol networkpolicy.ProxyProtocol, address, user, password string) *networkpolicy.RuntimePolicy {
	t.Helper()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(port)
	return &networkpolicy.RuntimePolicy{ProxyPassword: password, Policy: networkpolicy.JobNetworkPolicy{
		Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: protocol, Host: host, Port: n, Username: user}}}
}

func status(t *testing.T, e *Engine, j *job.Job) *job.EngineStatus {
	t.Helper()
	s, err := e.Status(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func inState(t *testing.T, e *Engine, j *job.Job, state string) {
	t.Helper()
	eventually(t, "state "+state, func() bool {
		s := status(t, e, j)
		if s.RawState == stateError && state != stateError {
			t.Fatalf("the torrent failed: %s", s.Error)
		}
		return s.RawState == state
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// addFile adds the .torrent for a job.
func (s *swarm) addFile(t *testing.T, e *Engine, id, dir string) *job.Job {
	t.Helper()
	must(t, e.SetTorrentPolicy(ctx, id, direct()))
	hash, err := e.AddTorrentFile(ctx, s.file, dir, id)
	must(t, err)
	return &job.Job{ID: id, EngineID: hash}
}

func (s *swarm) check(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || !bytes.Equal(got, s.content[name]) {
			t.Errorf("%s is wrong (%d bytes, %v)", name, len(got), err)
		}
	}
}

func select1(t *testing.T, e *Engine, j *job.Job, skip string) {
	t.Helper()
	files, err := e.GetFiles(ctx, j.EngineID)
	must(t, err)
	var selections []job.TorrentFileSelection
	for _, f := range files {
		p := job.PriorityNormal
		if strings.HasSuffix(f.Path, skip) {
			p = job.PrioritySkip
		}
		selections = append(selections, job.TorrentFileSelection{Index: f.Index, Priority: p})
	}
	must(t, e.SetFilePriorities(ctx, j.EngineID, selections))
}

// The whole way of a magnet link: list of files, choice, download, seeding up to the limit, removal.
func TestMagnet(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"one.bin": 700 << 10, "sub/two.bin": 300 << 10, "not wanted.bin": 400 << 10})
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	if _, err := e.AddMagnet(ctx, s.magnet, dir, "job_1"); err == nil {
		t.Fatal("the torrent connected although the network settings are not known")
	}
	must(t, e.SetTorrentPolicy(ctx, "job_1", direct()))
	hash, err := e.AddMagnet(ctx, s.magnet, dir, "job_1")
	must(t, err)
	j := &job.Job{ID: "job_1", EngineID: hash}
	inState(t, e, j, statePaused)
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("something was written before the user chose: %v", left)
	}
	if _, err := e.AddMagnet(ctx, s.magnet, dir, "job_2"); err == nil {
		t.Fatal("the same torrent was added twice")
	}
	if owner, _ := e.GetTorrentOwnership(ctx, hash); owner == nil || owner.Category != "godownloader" || owner.Tags[0] != "job_1" {
		t.Fatalf("owner %+v", owner)
	}
	info, err := e.GetTorrentInfo(ctx, hash)
	must(t, err)
	if info.Name != "Pictures" || info.TotalSize != 1400<<10 {
		t.Fatalf("info %+v", info)
	}

	select1(t, e, j, "not wanted.bin")
	ratio := 0.0001
	must(t, e.ApplySeedingPolicy(ctx, j, networkpolicy.SeedingPolicy{Mode: networkpolicy.SeedingModeRatio, RatioLimit: &ratio}))
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
	st := status(t, e, j)
	if st.Status != job.StatusSeeding || st.Progress != 100 || st.TotalBytes != 1000<<10 || st.CompletedBytes != st.TotalBytes {
		t.Fatalf("status %+v", st)
	}
	s.check(t, filepath.Join(dir, "Pictures"), "one.bin", "sub/two.bin")
	if _, err := os.Stat(filepath.Join(dir, "Pictures", "not wanted.bin")); err == nil {
		t.Error("the file that was not chosen is there")
	}

	it, _ := e.find(hash)
	it.mu.Lock()
	it.rec.Uploaded = 1 << 20
	it.mu.Unlock()
	inState(t, e, j, stateFinished)
	must(t, e.RemoveTorrent(ctx, hash, false))
	s.check(t, filepath.Join(dir, "Pictures"), "one.bin", "sub/two.bin")
	if left, _ := os.ReadDir(e.dir); len(left) != 0 {
		t.Errorf("the engine left %v", left)
	}
	if _, err := e.Status(ctx, j); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("status of a removed torrent: %v", err)
	}
}

// slow makes the download take long enough to be interrupted.
func slow(t *testing.T, e *Engine, j *job.Job) {
	t.Helper()
	must(t, e.SetDownloadLimit(ctx, j, 400<<10))
	must(t, e.Resume(ctx, j))
	eventually(t, "part of the download", func() bool {
		n := status(t, e, j).CompletedBytes
		return n > 500<<10 && n < 2<<20
	})
}

func TestPauseRestartAndResume(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"big.bin": 3 << 20})
	engineDir, dir := t.TempDir(), t.TempDir()
	e := newEngine(t, engineDir)
	j := s.addFile(t, e, "job_1", dir)
	inState(t, e, j, statePaused)
	slow(t, e, j)
	must(t, e.Pause(ctx, j))
	paused := status(t, e, j)
	if paused.RawState != statePaused || paused.CompletedBytes == 0 || paused.SpeedBytesPerSecond != 0 {
		t.Fatalf("paused %+v", paused)
	}
	eventually(t, "the tracker knows that it stopped", func() bool { return s.stopped.Load() > 0 })
	must(t, e.Resume(ctx, j))
	e.Shutdown()

	e = newEngine(t, engineDir)
	st := status(t, e, j)
	if st.RawState != stateDownloading || st.CompletedBytes < paused.CompletedBytes {
		t.Fatalf("after the restart %+v, before %+v", st, paused)
	}
	if err := e.Resume(ctx, j); err == nil {
		t.Fatal("connected without the network settings")
	}
	must(t, e.SetTorrentPolicy(ctx, "job_1", direct()))
	must(t, e.SetDownloadLimit(ctx, j, 0))
	must(t, e.Resume(ctx, j))
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
	s.check(t, filepath.Join(dir, "Pictures"), "big.bin")
	it, _ := e.find(j.EngineID)
	stats := it.run.torrent.Stats()
	if n := stats.BytesReadUsefulData.Int64(); n > 3<<20-paused.CompletedBytes+256<<10 {
		t.Errorf("%d bytes were loaded again", n)
	}
}

// After a crash the engine continues from its last checkpoint.
func TestCrash(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"big.bin": 3 << 20})
	engineDir, dir := t.TempDir(), t.TempDir()
	e := newEngine(t, engineDir)
	j := s.addFile(t, e, "job_1", dir)
	slow(t, e, j)
	it, _ := e.find(j.EngineID)
	must(t, it.checkpoint(it.run))
	copied := t.TempDir()
	must(t, os.CopyFS(copied, os.DirFS(engineDir)))
	it.mu.Lock()
	r := it.run
	it.mu.Unlock()
	r.client.Close() // the process is gone: nothing else is saved
	_, _ = r.store.close()

	after := newEngine(t, copied)
	if n := status(t, after, j).CompletedBytes; n < 256<<10 {
		t.Fatalf("only %d bytes are left", n)
	}
	must(t, after.SetTorrentPolicy(ctx, "job_1", direct()))
	must(t, after.SetDownloadLimit(ctx, j, 0))
	must(t, after.Resume(ctx, j))
	inState(t, after, j, stateSeeding)
	s.check(t, filepath.Join(dir, "Pictures"), "big.bin")
}

func TestCancelLeavesNothing(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"sub/big.bin": 3 << 20})
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "mine.txt"), []byte("mine"), 0o644))
	j := s.addFile(t, e, "job_1", dir)
	slow(t, e, j)
	must(t, e.Cancel(ctx, j))
	must(t, e.Cancel(ctx, j))
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "mine.txt" {
		t.Errorf("left: %v", left)
	}
	if left, _ := os.ReadDir(e.dir); len(left) != 0 {
		t.Errorf("the engine left %v", left)
	}
}

func TestFilesOfTheUserAreNotTouched(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 100 << 10})
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	mine := filepath.Join(dir, "Pictures", "a.bin")
	must(t, os.MkdirAll(filepath.Dir(mine), 0o755))
	must(t, os.WriteFile(mine, []byte("mine"), 0o644))
	j := s.addFile(t, e, "job_1", dir)
	files, err := e.GetFiles(ctx, j.EngineID)
	must(t, err)
	if files[0].Path != "Pictures (1)/a.bin" {
		t.Fatalf("path %s", files[0].Path)
	}
	// Something takes that name too before the download starts.
	must(t, os.Mkdir(filepath.Join(dir, "Pictures (1)"), 0o755))
	if err := e.Resume(ctx, j); err == nil || !strings.Contains(err.Error(), "already contains") {
		t.Fatalf("got %v", err)
	}
	must(t, os.Remove(filepath.Join(dir, "Pictures (1)")))
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
	s.check(t, filepath.Join(dir, "Pictures (1)"), "a.bin")
	if got, _ := os.ReadFile(mine); string(got) != "mine" {
		t.Error("the file of the user was changed")
	}
}

func TestDriveError(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 300 << 10})
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	j := s.addFile(t, e, "job_1", dir)
	// A folder where the unfinished file belongs: it cannot be written.
	it, _ := e.find(j.EngineID)
	it.mu.Lock()
	it.rec.Started = true
	it.mu.Unlock()
	blocked := filepath.Join(dir, "Pictures", "a.bin"+partSuffix)
	must(t, os.MkdirAll(blocked, 0o755))
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateError)
	if st := status(t, e, j); st.Status != job.StatusFailed || st.Error == "" {
		t.Fatalf("status %+v", st)
	}
	must(t, os.Remove(blocked))
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
	s.check(t, filepath.Join(dir, "Pictures"), "a.bin")
}

// connectProxy is an HTTP proxy that counts what goes through it.
func connectProxy(t *testing.T, authorization string) (address string, tunnels, requests *atomic.Int32) {
	t.Helper()
	tunnels, requests = new(atomic.Int32), new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != authorization {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if r.Method != http.MethodConnect {
			requests.Add(1)
			r.RequestURI = ""
			r.Header.Del("Proxy-Authorization")
			res, err := http.DefaultTransport.RoundTrip(r)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer res.Body.Close()
			w.WriteHeader(res.StatusCode)
			_, _ = io.Copy(w, res.Body)
			return
		}
		target, err := net.Dial("tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		tunnels.Add(1)
		client, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(client, "HTTP/1.1 200 OK\r\n\r\n")
		pipe(client, buffered.Reader, target)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), tunnels, requests
}

func pipe(client net.Conn, from *bufio.Reader, target net.Conn) {
	go func() { _, _ = io.Copy(target, from); target.Close() }()
	go func() { _, _ = io.Copy(client, target); client.Close() }()
}

// socksProxy is a small SOCKS5 proxy with a password.
func socksProxy(t *testing.T) (address string, tunnels *atomic.Int32) {
	t.Helper()
	tunnels = new(atomic.Int32)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { l.Close() })
	serve := func(c net.Conn) {
		r := bufio.NewReader(c)
		read := func(n int) []byte { b := make([]byte, n); _, _ = io.ReadFull(r, b); return b }
		read(int(read(2)[1]))
		_, _ = c.Write([]byte{5, 2})
		read(1)
		user := string(read(int(read(1)[0])))
		password := string(read(int(read(1)[0])))
		if user != "me" || password != "secret" {
			c.Close()
			return
		}
		_, _ = c.Write([]byte{1, 0})
		var host string
		switch read(4)[3] {
		case 1:
			host = net.IP(read(4)).String()
		case 3:
			host = string(read(int(read(1)[0])))
		default:
			host = net.IP(read(16)).String()
		}
		port := read(2)
		target, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port[0])<<8|int(port[1]))))
		if err != nil {
			c.Close()
			return
		}
		tunnels.Add(1)
		_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		pipe(c, r, target)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return l.Addr().String(), tunnels
}

func TestEverythingGoesThroughTheProxy(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 500 << 10})
	httpAddress, tunnels, requests := connectProxy(t, "Basic bWU6c2VjcmV0") // me:secret
	socksAddress, socksTunnels := socksProxy(t)

	for _, protocol := range []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolSOCKS5} {
		t.Run(string(protocol), func(t *testing.T) {
			address := httpAddress
			if protocol == networkpolicy.ProxyProtocolSOCKS5 {
				address = socksAddress
			}
			e, dir := newEngine(t, t.TempDir()), t.TempDir()
			before := s.asked.Load()
			must(t, e.SetTorrentPolicy(ctx, "job_1", through(t, protocol, address, "me", "secret")))
			hash, err := e.AddMagnet(ctx, s.magnet, dir, "job_1")
			must(t, err)
			j := &job.Job{ID: "job_1", EngineID: hash}
			inState(t, e, j, statePaused)
			must(t, e.Resume(ctx, j))
			it, _ := e.find(hash)
			if n := len(it.run.client.ListenAddrs()); n != 1 || it.run.client.LocalPort() != 1 {
				t.Errorf("the torrent listens on %v", it.run.client.ListenAddrs())
			}
			if n := len(it.run.client.DhtServers()); n != 0 {
				t.Error("DHT is on")
			}
			inState(t, e, j, stateSeeding)
			s.check(t, filepath.Join(dir, "Pictures"), "a.bin")
			trackerCalls := s.asked.Load() - before
			if protocol == networkpolicy.ProxyProtocolHTTP {
				if tunnels.Load() == 0 || requests.Load() < trackerCalls || trackerCalls == 0 {
					t.Errorf("%d connections and %d of %d requests to the tracker went through the proxy", tunnels.Load(), requests.Load(), trackerCalls)
				}
			} else if socksTunnels.Load() < 2 {
				t.Errorf("%d connections went through the proxy", socksTunnels.Load())
			}
		})
	}
}

// When the proxy does not work the torrent waits. It does not try without the proxy.
func TestBrokenProxyIsNotBypassed(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 100 << 10})
	address, _, _ := connectProxy(t, "Basic something else")
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	j := s.addFile(t, e, "job_1", dir)
	must(t, e.SetTorrentPolicy(ctx, "job_1", through(t, networkpolicy.ProxyProtocolHTTP, address, "", "")))
	must(t, e.Resume(ctx, j))
	time.Sleep(2 * time.Second)
	if n := s.asked.Load(); n != 0 {
		t.Errorf("the tracker was asked %d times without the proxy", n)
	}
	if st := status(t, e, j); st.CompletedBytes != 0 || st.RawState != stateDownloading {
		t.Errorf("status %+v", st)
	}
	// The user corrects the settings while it runs.
	must(t, e.SetTorrentPolicy(ctx, "job_1", direct()))
	inState(t, e, j, stateSeeding)

	if err := e.SetTorrentPolicy(ctx, "job_1", through(t, networkpolicy.ProxyProtocolHTTPS, address, "", "")); err == nil {
		t.Error("a proxy type that is not supported was accepted")
	}
	it, _ := e.find(j.EngineID)
	if it.run != nil {
		t.Error("the torrent stays connected without its proxy")
	}
}

func TestPrivateTorrent(t *testing.T) {
	s := newSwarm(t, "private", map[string]int{"a.bin": 50 << 10})
	e := newEngine(t, t.TempDir())
	j := s.addFile(t, e, "job_1", t.TempDir())
	if private, err := e.GetTorrentPrivacy(ctx, j); err != nil || !private {
		t.Fatalf("private: %v %v", private, err)
	}
	cfg := connection{}.config(true, nil, nil)
	if !cfg.NoDHT || !cfg.DisablePEX {
		t.Error("a private torrent uses other ways than its tracker to find people")
	}
	if cfg = (connection{}).config(false, nil, nil); cfg.NoDHT || cfg.DisablePEX || !cfg.NoDefaultPortForwarding {
		t.Error("an ordinary torrent is limited, or changes the router")
	}
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
}

// Newer torrents have both kinds of hashes, and gaps between the files.
func TestHybridTorrent(t *testing.T) {
	s := newSwarm(t, "hybrid", map[string]int{"a.bin": 100 << 10, "b.bin": 70 << 10, "c.bin": 5})
	for _, magnet := range []bool{false, true} {
		e, dir := newEngine(t, t.TempDir()), t.TempDir()
		var j *job.Job
		if magnet {
			must(t, e.SetTorrentPolicy(ctx, "job_1", direct()))
			hash, err := e.AddMagnet(ctx, s.magnet, dir, "job_1")
			must(t, err)
			j = &job.Job{ID: "job_1", EngineID: hash}
		} else {
			j = s.addFile(t, e, "job_1", dir)
		}
		inState(t, e, j, statePaused)
		files, err := e.GetFiles(ctx, j.EngineID)
		must(t, err)
		if len(files) != 3 {
			t.Fatalf("files %+v", files)
		}
		must(t, e.Resume(ctx, j))
		inState(t, e, j, stateSeeding)
		s.check(t, filepath.Join(dir, "Pictures"), "a.bin", "b.bin", "c.bin")
		if st := status(t, e, j); st.TotalBytes != 170<<10+5 || st.Progress != 100 {
			t.Errorf("status %+v", st)
		}
	}
}

func TestTrackersAndWebSeeds(t *testing.T) {
	u, _ := connectionFor(through(t, networkpolicy.ProxyProtocolSOCKS5, "127.0.0.1:9", "", ""))
	tiers := [][]string{{"udp://a.example:1/announce", "https://b.example/announce"}, {"wss://c.example", "no address", "http://me:pw@d.example/a", "http://d.example/ä b"}}
	if got := u.trackers(tiers, false); len(got) != 1 || len(got[0]) != 1 || got[0][0] != "https://b.example/announce" {
		t.Errorf("with a proxy: %v", got)
	}
	if got := (connection{}).trackers(tiers, false); len(got) != 1 || len(got[0]) != 2 {
		t.Errorf("without a proxy: %v", got)
	}
	seeds := connection{}.webSeeds([]string{
		"http://127.0.0.1/x", "http://192.168.1.1/x", "http://localhost/x", "http://router/x", "http://[::1]/x",
		"http://[::ffff:10.0.0.1]/x", "ftp://a.example/x", "http://169.254.169.254/x", "https://files.example/x",
	})
	if len(seeds) != 1 || seeds[0] != "https://files.example/x" {
		t.Errorf("web seeds: %v", seeds)
	}
}

func TestDamagedFilesOfTheEngine(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "x.json"), []byte("{"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "y.json"), []byte(`{"hash":"other"}`), 0o644))
	if e := newEngine(t, dir); len(e.items) != 0 {
		t.Error("a damaged record was used")
	}
	broken := filepath.Join(t.TempDir(), "b.torrent")
	must(t, os.WriteFile(broken, []byte("d4:infod6:lengthi5eee"), 0o644))
	if _, err := newEngine(t, t.TempDir()).AddTorrentFile(ctx, broken, t.TempDir(), "job_1"); err == nil {
		t.Error("a damaged torrent was accepted")
	}
}

// After an error, for example a full drive, a retry goes on with what is there.
func TestRetryAfterAnError(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"big.bin": 3 << 20})
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	j := s.addFile(t, e, "job_1", dir)
	slow(t, e, j)
	it, _ := e.find(j.EngineID)
	it.fail(it.run, os.ErrPermission)
	inState(t, e, j, stateError)
	eventually(t, "the torrent is closed", func() bool { it.mu.Lock(); defer it.mu.Unlock(); return it.run == nil })
	must(t, e.AdoptTorrent(ctx, j.EngineID, "job_1"))
	before := status(t, e, j)
	if before.RawState != statePaused || before.CompletedBytes < 256<<10 {
		t.Fatalf("after the error %+v", before)
	}
	must(t, e.SetDownloadLimit(ctx, j, 0))
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
	s.check(t, filepath.Join(dir, "Pictures"), "big.bin")
	stats := it.run.torrent.Stats()
	if n := stats.BytesReadUsefulData.Int64(); n > 3<<20-before.CompletedBytes+256<<10 {
		t.Errorf("%d bytes were loaded again", n)
	}
}

// A drive that is not connected yet must not cost the progress, and moved files are not loaded again without a question.
func TestDriveIsNotConnected(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"big.bin": 3 << 20})
	engineDir, drive := t.TempDir(), filepath.Join(t.TempDir(), "drive")
	away := drive + " away"
	e := newEngine(t, engineDir)
	j := s.addFile(t, e, "job_1", drive)
	slow(t, e, j)
	must(t, e.Pause(ctx, j))
	paused := status(t, e, j).CompletedBytes
	restart := func() {
		t.Helper()
		e.Shutdown()
		e = newEngine(t, engineDir)
		must(t, e.SetTorrentPolicy(ctx, "job_1", direct()))
		must(t, e.SetDownloadLimit(ctx, j, 0))
	}

	must(t, os.Rename(drive, away))
	restart()
	if err := e.Resume(ctx, j); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
		t.Fatalf("without the drive: %v", err)
	}
	restart()
	must(t, os.Rename(away, drive))
	if st := status(t, e, j); st.RawState != statePaused || st.CompletedBytes != paused {
		t.Fatalf("%d bytes before, then %+v", paused, st)
	}
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)

	restart()
	file := filepath.Join(drive, "Pictures", "big.bin")
	must(t, os.Rename(file, file+".moved"))
	if err := e.Resume(ctx, j); err == nil || !strings.Contains(err.Error(), "moved") {
		t.Fatalf("with moved files: %v", err)
	}
	if _, err := os.Stat(file + partSuffix); err == nil {
		t.Error("the torrent was loaded again")
	}
	must(t, os.WriteFile(file, []byte("something else"), 0o644))
	it, _ := e.find(j.EngineID)
	it.mu.Lock()
	it.rec.Done = true
	it.mu.Unlock()
	for range 2 {
		if err := e.Resume(ctx, j); err == nil || !strings.Contains(err.Error(), "was changed") {
			t.Fatalf("with a changed file: %v", err)
		}
	}
	must(t, os.Remove(file))
	must(t, os.Rename(file+".moved", file+".old"))
	if err := e.Resume(ctx, j); err == nil {
		t.Fatal("with a deleted file")
	}
	must(t, e.Resume(ctx, j)) // now the user wants it
	inState(t, e, j, stateSeeding)
	s.check(t, filepath.Join(drive, "Pictures"), "big.bin")
}

// Somebody can wait for a torrent while it is removed.
func TestRemovedTorrentStaysRemoved(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 100 << 10})
	e := newEngine(t, t.TempDir())
	j := s.addFile(t, e, "job_1", t.TempDir())
	it, _ := e.find(j.EngineID)
	must(t, e.RemoveTorrent(ctx, j.EngineID, false))
	_ = it.stop()
	_ = it.start()
	_ = it.save()
	_ = it.choose([]job.TorrentFileSelection{{Index: 0, Priority: job.PrioritySkip}})
	if left, _ := os.ReadDir(e.dir); len(left) != 0 {
		t.Errorf("the engine left %v", left)
	}
}

// Files that are gone need space again, and files that cannot be deleted are not forgotten.
func TestFilesThatAreGoneOrInUse(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 200 << 10, "b.bin": 200 << 10})
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	j := s.addFile(t, e, "job_1", dir)
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
	must(t, e.Pause(ctx, j))
	path := func(name string) string { return filepath.Join(dir, "Pictures", name) }
	must(t, os.Remove(path("a.bin")))
	select1(t, e, j, "nothing")
	if n := status(t, e, j).CompletedBytes; n != 200<<10 {
		t.Errorf("%d bytes count as loaded", n)
	}
	files, err := e.GetFiles(ctx, j.EngineID)
	must(t, err)
	if files[0].Progress+files[1].Progress != 100 {
		t.Errorf("files %+v", files)
	}

	// A folder with something in it instead of the file cannot be deleted.
	must(t, os.MkdirAll(filepath.Join(path("a.bin"), "x"), 0o755))
	if err := e.RemoveTorrent(ctx, j.EngineID, true); err == nil {
		t.Fatal("no error")
	}
	must(t, os.RemoveAll(path("a.bin")))
	must(t, e.RemoveTorrent(ctx, j.EngineID, true))
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// On a fast line much more than a few megabytes would be lost in the time between two checkpoints.
func TestFastDownloadIsSavedMoreOften(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"big.bin": 3 << 20})
	e := newEngine(t, t.TempDir())
	e.checkpointBytes = 200 << 10
	j := s.addFile(t, e, "job_1", t.TempDir())
	slow(t, e, j)
	it, _ := e.find(j.EngineID)
	eventually(t, "the progress is saved", func() bool {
		it.mu.Lock()
		defer it.mu.Unlock()
		n := it.have(it.files[0])
		return n >= 400<<10 && n < 3<<20 // it is saved at the end in any case
	})
}

// Only one other person has the files, and the connection breaks. The next question to a tracker can be half an hour away.
func TestLostConnectionIsMadeAgain(t *testing.T) {
	t.Run("nobody is left", func(t *testing.T) { lostConnection(t, false) })
	t.Run("somebody without the data is left", func(t *testing.T) { lostConnection(t, true) })
}

// connectOther adds somebody to the swarm who has only what this PC gives them.
func (s *swarm) connectOther(t *testing.T) *lib.Torrent {
	t.Helper()
	cfg := lib.NewDefaultClientConfig()
	local(cfg)
	cfg.ListenPort, cfg.Seed, cfg.NoDefaultPortForwarding, cfg.DisableTrackers, cfg.DisablePEX = 0, true, true, true, true
	cfg.DefaultStorage = storage.NewFileWithCompletion(t.TempDir(), storage.NewMapPieceCompletion())
	client, err := (connection{}).open(cfg)
	must(t, err)
	t.Cleanup(func() { client.Close() })
	mi, err := metainfo.LoadFromFile(s.file)
	must(t, err)
	added, err := client.AddTorrent(mi)
	must(t, err)
	added.DownloadAll()
	s.announce("127.0.0.1:" + strconv.Itoa(client.LocalPort()))
	return added
}

func lostConnection(t *testing.T, idle bool) {
	s := newSwarm(t, "", map[string]int{"big.bin": 3 << 20})
	relay, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer relay.Close()
	seeder := s.peers[0]
	var broken atomic.Int32
	var other atomic.Pointer[lib.Torrent]
	start := time.Now()
	go func() {
		for {
			conn, err := relay.Accept()
			if err != nil {
				return
			}
			for end := time.Now().Add(10 * time.Second); idle && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				if o := other.Load(); o != nil && o.Stats().ActivePeers > 0 {
					break // the seeder is lost while somebody else is connected
				}
			}
			target, err := net.Dial("tcp", seeder)
			if err != nil {
				conn.Close()
				continue
			}
			go func() { _, _ = io.Copy(target, conn); target.Close() }()
			go func() {
				defer conn.Close()
				defer target.Close()
				if broken.Load() < 2 || time.Since(start) < time.Second { // longer than the library tries by itself
					_, _ = io.CopyN(conn, target, 100<<10)
					broken.Add(1)
					return
				}
				_, _ = io.Copy(conn, target)
			}()
		}
	}()
	s.mu.Lock()
	s.peers = []string{relay.Addr().String()}
	s.mu.Unlock()
	if idle {
		other.Store(s.connectOther(t))
	}
	e, dir := newEngine(t, t.TempDir()), t.TempDir()
	j := s.addFile(t, e, "job_1", dir)
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
	s.check(t, filepath.Join(dir, "Pictures"), "big.bin")
	if broken.Load() < 2 { // two connections can break at the same time
		t.Errorf("the connection broke %d times", broken.Load())
	}
}

// Whoever sees that a torrent stopped by itself can start it again at once. Its connection must count as ended by then, or
// the start does nothing and the torrent stands still.
func TestStartRightAfterAnError(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 100 << 10})
	e := newEngine(t, t.TempDir())
	j := s.addFile(t, e, "job_1", t.TempDir())
	it, _ := e.find(j.EngineID)
	for range 20 {
		must(t, e.Resume(ctx, j))
		it.mu.Lock()
		r := it.run
		it.mu.Unlock()
		if r == nil {
			t.Fatal("the torrent is not connected after the start")
		}
		go it.fail(r, os.ErrPermission)
		for seen := false; !seen; {
			it.mu.Lock()
			if seen = it.rec.Failure != ""; seen && !r.over.Load() {
				it.mu.Unlock()
				t.Fatal("the error is visible before the connection has ended")
			}
			it.mu.Unlock()
		}
	}
	must(t, e.Resume(ctx, j))
	inState(t, e, j, stateSeeding)
}

// Many addresses that never answer do not push out the one that did.
func TestAddressThatWorkedIsRemembered(t *testing.T) {
	var m peerMemory
	addresses := func(from int) (peers []lib.PeerInfo) {
		for i := range 3 * manyPeers {
			peers = append(peers, lib.PeerInfo{Addr: lib.StringAddr("192.0.2.1:" + strconv.Itoa(from+i))})
		}
		return peers
	}
	remember(&m.heard, addresses(1)...)
	m.connecting(&lib.Peer{RemoteAddr: lib.StringAddr("192.0.2.2:1")})
	remember(&m.heard, addresses(10000)...)
	if len(m.worked) != 1 || len(m.heard) != manyPeers {
		t.Fatalf("%d worked, %d heard", len(m.worked), len(m.heard))
	}
}

// Data that arrives while the user pauses is not an error of the torrent.
func TestDataAfterTheEndIsNoError(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 100 << 10})
	e := newEngine(t, t.TempDir())
	j := s.addFile(t, e, "job_1", t.TempDir())
	must(t, e.Resume(ctx, j))
	it, _ := e.find(j.EngineID)
	it.mu.Lock()
	r := it.run
	it.mu.Unlock()
	it.fail(r, fmt.Errorf("writing chunk: %w", errStoreClosed))
	must(t, e.Pause(ctx, j))
	if got := status(t, e, j); got.RawState == stateError {
		t.Fatalf("the pause became an error: %s", got.Error)
	}
}

func TestChangesWhileConnecting(t *testing.T) {
	s := newSwarm(t, "", map[string]int{"a.bin": 100 << 10})
	e := newEngine(t, t.TempDir())
	j := s.addFile(t, e, "job_1", t.TempDir())
	e.adjust = func(cfg *lib.ClientConfig) {
		local(cfg)
		must(t, e.SetDownloadLimit(ctx, j, 1000))
		must(t, e.SetUploadLimit(ctx, j, 2000))
		must(t, e.AddTrackers(ctx, j, []string{"http://192.168.7.7:99/announce"}))
	}
	must(t, e.Resume(ctx, j))
	it, _ := e.find(j.EngineID)
	it.mu.Lock()
	defer it.mu.Unlock()
	r := it.run
	if r == nil || r.down.Limit() != 1000 || r.up.Limit() != 2000 {
		t.Fatal("the limits are not used")
	}
	mi := r.torrent.Metainfo()
	if !r.gate.in(r.gate.user, "192.168.7.7:99") || !slices.ContainsFunc(mi.AnnounceList, func(tier []string) bool {
		return slices.Contains(tier, "http://192.168.7.7:99/announce")
	}) {
		t.Fatalf("the tracker is not used: %v", mi.AnnounceList)
	}
}
