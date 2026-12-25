// Command perf measures the speed and the resources of the download core, so that a later version can be compared with
// this one. Downloads come from a second process on the same PC, so the network has no influence.
//
//	go run ./tools/perf -out perf.json            measure and save
//	go run ./tools/perf -compare perf.json        measure and compare with saved values of the SAME PC
//
// Exit code 1 means that a value is clearly worse than the saved one. Close other programs before measuring.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"downloader/internal/app"
	"downloader/internal/config"
	"downloader/internal/database"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/tools/internal/isolated"
)

const (
	history    = 5000      // finished downloads in the list
	largeSize  = 512 << 20 // bytes of the large file
	smallFiles = 200       // number of the small files
	smallSize  = 64 << 10  // bytes of each
	atOnce     = 8         // downloads that run at the same time
	idleTime   = 10 * time.Second
	giveUp     = 3 * time.Minute // for one step
)

// value is one result. A change counts as worse only when it exceeds worseBy and also slack, which is in the same unit:
// very small values vary a lot in relation to their size.
type value struct {
	Name   string  `json:"name"`
	Unit   string  `json:"unit"`
	Value  float64 `json:"value"`
	higher bool    // higher is better
	slack  float64
}

const worseBy = 1.5

type report struct {
	Date   string  `json:"date"`
	System string  `json:"system"`
	Values []value `json:"values"`
}

func main() {
	out := flag.String("out", "", "file for the results")
	compare := flag.String("compare", "", "file with earlier results of the same PC")
	runs := flag.Int("runs", 3, "repetitions of each download; the middle one counts")
	serve := flag.Bool("serve", false, "internal: be the file server")
	flag.Parse()
	if *serve {
		serveFiles()
		return
	}
	ok, err := run(*out, *compare, max(*runs, 1))
	if err != nil {
		fmt.Fprintln(os.Stderr, "perf:", err)
	}
	if err != nil || !ok {
		os.Exit(1)
	}
}

func run(out, compare string, runs int) (bool, error) {
	var old *report
	if compare != "" { // first, so that a wrong name does not cost a measurement
		data, err := os.ReadFile(compare)
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(data, &old); err != nil || old == nil {
			return false, fmt.Errorf("%s holds no results: %v", compare, err)
		}
	}
	now, err := measure(runs)
	if err != nil {
		return false, err
	}
	ok := show(now, old)
	if out != "" {
		data, err := json.MarshalIndent(now, "", "  ")
		if err != nil {
			return false, err
		}
		if err := os.WriteFile(out, append(data, '\n'), 0o644); err != nil {
			return false, err
		}
	}
	return ok, nil
}

// show prints the results and reports whether none is clearly worse than before.
func show(now, old *report) bool {
	ok := true
	if old != nil {
		fmt.Printf("compared with %s, %s\n", old.Date, old.System)
	}
	for _, v := range now.Values {
		line := fmt.Sprintf("%-52s %9.1f %-5s", v.Name, v.Value, v.Unit)
		if before, found := old.find(v); found {
			line += fmt.Sprintf("  before %9.1f", before)
			if v.worseThan(before) {
				line += "  WORSE"
				ok = false
			}
		}
		fmt.Println(line)
	}
	return ok
}

func (r *report) find(v value) (float64, bool) {
	if r == nil {
		return 0, false
	}
	i := slices.IndexFunc(r.Values, func(o value) bool { return o.Name == v.Name && o.Unit == v.Unit })
	if i < 0 {
		return 0, false
	}
	return r.Values[i].Value, true
}

func (v value) worseThan(before float64) bool {
	if before <= 0 || v.Value <= 0 { // not measured
		return false
	}
	if v.higher {
		return v.Value*worseBy < before && before-v.Value > v.slack
	}
	return v.Value > before*worseBy && v.Value-before > v.slack
}

func measure(runs int) (*report, error) {
	if err := isolated.Environment(); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp("", "godownloader-perf-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(root) }()
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)

	url, stopServer, err := startServer()
	if err != nil {
		return nil, err
	}
	defer stopServer()

	r := &report{Date: time.Now().Format("2006-01-02"), System: fmt.Sprintf("%s/%s, %d processors", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())}
	add := func(name, unit string, v float64, higher bool, slack float64) {
		r.Values = append(r.Values, value{Name: name, Unit: unit, Value: v, higher: higher, slack: slack})
	}
	ctx := context.Background()
	cfg := isolated.Config(root)

	// The first start creates the database.
	c, err := start(root, cfg)
	if err != nil {
		return nil, err
	}
	if err := c.close(); err != nil {
		return nil, err
	}
	if err := fillHistory(ctx, root, cfg.DownloadDir); err != nil {
		return nil, fmt.Errorf("filling the list: %w", err)
	}

	var starts []float64
	for i := range runs {
		begin := time.Now()
		if c, err = start(root, cfg); err != nil {
			return nil, err
		}
		starts = append(starts, ms(time.Since(begin)))
		if i < runs-1 {
			if err := c.close(); err != nil {
				return nil, err
			}
		}
	}
	defer func() { _ = c.close() }()
	add(fmt.Sprintf("Start with %d finished downloads", history), "ms", middle(starts), false, 200)

	var lists []float64
	for range 10 {
		begin := time.Now()
		snapshot, err := c.core.Manager().GetSyncSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		if len(snapshot.Jobs) != history {
			return nil, fmt.Errorf("the list has %d downloads instead of %d", len(snapshot.Jobs), history)
		}
		if err := json.NewEncoder(io.Discard).Encode(snapshot); err != nil {
			return nil, err
		}
		lists = append(lists, ms(time.Since(begin)))
	}
	add("Whole list for the window", "ms", middle(lists), false, 50)

	time.Sleep(2 * time.Second) // work after the start
	runtime.GC()
	add("Memory at rest", "MB", privateMemory()/(1<<20), false, 20)
	cpu := cpuTime()
	time.Sleep(idleTime)
	add("Processor time at rest, per minute", "ms", ms(cpuTime()-cpu)*float64(time.Minute/idleTime), false, 300)

	for _, connections := range []int{1, 4} {
		var speeds, costs, peaks []float64
		for i := range runs {
			peak := watchMemory()
			cpu, begin := cpuTime(), time.Now()
			ids, err := c.add(ctx, connections, fmt.Sprintf("%s/%d/large-%d-%d.bin", url, largeSize, connections, i))
			if err == nil {
				err = c.finish(ctx, ids, largeSize)
			}
			peaks = append(peaks, peak()/(1<<20))
			if err != nil {
				return nil, err
			}
			speeds = append(speeds, largeSize/1e6/time.Since(begin).Seconds())
			costs = append(costs, ms(cpuTime()-cpu)/(largeSize/float64(1<<30)))
			if err := c.remove(ctx, ids); err != nil {
				return nil, err
			}
		}
		name := fmt.Sprintf("Large file, %d connections", connections)
		if connections == 1 {
			name = "Large file, 1 connection"
		}
		add(name, "MB/s", middle(speeds), true, 0)
		add(name+": processor time per GB", "ms", middle(costs), false, 300)
		add(name+": highest memory", "MB", middle(peaks), false, 30)
	}

	var times, adds []float64
	for i := range runs {
		urls := make([]string, smallFiles)
		for n := range urls {
			urls[n] = fmt.Sprintf("%s/%d/small-%d-%d.bin", url, smallSize, i, n)
		}
		begin := time.Now()
		ids, err := c.add(ctx, 4, urls...)
		if err != nil {
			return nil, err
		}
		adds = append(adds, ms(time.Since(begin))/smallFiles)
		if err := c.finish(ctx, ids, smallSize); err != nil {
			return nil, err
		}
		times = append(times, time.Since(begin).Seconds())
		if err := c.remove(ctx, ids); err != nil {
			return nil, err
		}
	}
	add("Adding one download", "ms", middle(adds), false, 20)
	add(fmt.Sprintf("%d small files", smallFiles), "s", middle(times), false, 2)
	return r, nil
}

type running struct {
	core *app.App
	stop context.CancelFunc
}

func start(root string, cfg *config.Config) (*running, error) {
	core, err := isolated.New(root, cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &running{core: core, stop: cancel}
	if err := cfg.EnsureDirectories(); err != nil {
		return nil, errors.Join(err, c.close())
	}
	if err := core.Start(ctx); err != nil {
		return nil, errors.Join(err, c.close())
	}
	if _, err := core.Settings().UpdateQueueSettings(ctx, atOnce); err != nil {
		return nil, errors.Join(err, c.close())
	}
	return c, nil
}

func (c *running) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	defer c.stop()
	return c.core.Shutdown(ctx)
}

func (c *running) add(ctx context.Context, connections int, urls ...string) ([]string, error) {
	policy := &networkpolicy.JobNetworkPolicyOverride{DirectConnections: &networkpolicy.DirectConnectionPolicy{
		Split: connections, MaxConnectionsPerServer: connections, MinSplitSizeBytes: 20 << 20}}
	ids := make([]string, 0, len(urls))
	for _, url := range urls {
		j, err := c.core.Manager().CreateWithOptions(ctx, url, job.CreateOptions{NetworkPolicy: policy})
		if err != nil {
			return nil, err
		}
		ids = append(ids, j.ID)
	}
	return ids, nil
}

// finish waits for the downloads and checks the size of the files. Their content is the subject of tools/soak.
func (c *running) finish(ctx context.Context, ids []string, size int64) error {
	deadline := time.Now().Add(giveUp)
	for _, id := range ids {
		for {
			j, err := c.core.Manager().Get(ctx, id)
			if err != nil {
				return err
			}
			if j.Status == job.StatusCompleted {
				if info, err := os.Stat(j.FinalPath); err != nil || info.Size() != size {
					return fmt.Errorf("%s is wrong: %v", j.FinalPath, err)
				}
				break
			}
			if j.Status == job.StatusFailed || time.Now().After(deadline) {
				return fmt.Errorf("%s is %s: %s", j.Source, j.Status, j.Error)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	return nil
}

func (c *running) remove(ctx context.Context, ids []string) error {
	for _, id := range ids {
		if err := c.core.Manager().Delete(ctx, id, job.DeleteJobOptions{DeleteFiles: true}); err != nil {
			return err
		}
	}
	return nil
}

// fillHistory writes finished downloads into the database, in one transaction because the usual way takes minutes.
func fillHistory(ctx context.Context, root, dir string) error {
	db, err := database.New(isolated.DBPath(root))
	if err != nil {
		return err
	}
	defer db.Close()
	begin := time.Now().UTC().Add(-history * time.Minute)
	first := &job.Job{ID: "history-0", Type: job.TypeDownload, Source: "https://example.com/files/0/archive.zip", Name: "archive.zip",
		Status: job.StatusCompleted, TotalBytes: 1 << 20, CompletedBytes: 1 << 20, Progress: 100, Engine: "native_http",
		DestinationDir: dir, FinalPath: filepath.Join(dir, "archive.zip"), CreatedAt: begin, UpdatedAt: begin}
	if err := database.NewSQLiteJobRepository(db).Create(ctx, first); err != nil {
		return err
	}
	return db.Transaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT * FROM jobs WHERE id = ?`, first.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			return err
		}
		row, into := make([]any, len(columns)), make([]any, len(columns))
		for i := range row {
			into[i] = &row[i]
		}
		if !rows.Next() {
			return errors.Join(errors.New("the first entry is missing"), rows.Err())
		}
		if err := rows.Scan(into...); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		insert, err := tx.PrepareContext(ctx, fmt.Sprintf(`INSERT INTO jobs (%s) VALUES (?%s)`,
			strings.Join(columns, ", "), strings.Repeat(", ?", len(columns)-1)))
		if err != nil {
			return err
		}
		defer insert.Close()
		for n := 1; n < history; n++ {
			at := begin.Add(time.Duration(n) * time.Minute)
			for i, column := range columns {
				switch column {
				case "id":
					row[i] = fmt.Sprintf("history-%d", n)
				case "source":
					row[i] = fmt.Sprintf("https://example.com/files/%d/archive.zip", n)
				case "created_at", "updated_at":
					row[i] = at
				}
			}
			if _, err := insert.ExecContext(ctx, row...); err != nil {
				return err
			}
		}
		return nil
	})
}

// watchMemory notes the highest use of memory until the returned function is called.
func watchMemory() func() float64 {
	stop, result := make(chan struct{}), make(chan float64)
	go func() {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		highest := privateMemory()
		for {
			select {
			case <-tick.C:
				highest = max(highest, privateMemory())
			case <-stop:
				result <- highest
				return
			}
		}
	}()
	return func() float64 { close(stop); return <-result }
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func middle(values []float64) float64 {
	slices.Sort(values)
	return values[len(values)/2]
}

// startServer runs this program a second time as the file server, so that its work is not counted.
func startServer() (string, func(), error) {
	self, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	cmd := exec.Command(self, "-serve")
	in, err := cmd.StdinPipe() // it ends when this pipe closes, also when this process is killed
	if err != nil {
		return "", nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	stop := func() { _ = in.Close(); _ = cmd.Wait() }
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		stop()
		return "", nil, fmt.Errorf("the file server does not start: %w", err)
	}
	return strings.TrimSpace(line), stop, nil
}

// serveFiles answers /<size>/<name> with that many bytes, until the standard input ends.
func serveFiles() {
	block := make([]byte, 1<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(block)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, err := strconv.ParseInt(strings.Split(r.URL.Path, "/")[1], 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", strconv.Quote(r.URL.Path))
		http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(repeated(block), 0, size))
	}))
	defer server.Close()
	fmt.Println(server.URL)
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// repeated is a file without an end that consists of the same block again and again.
type repeated []byte

func (b repeated) ReadAt(p []byte, at int64) (int, error) {
	for n := 0; n < len(p); {
		n += copy(p[n:], b[(at+int64(n))%int64(len(b)):])
	}
	return len(p), nil
}
