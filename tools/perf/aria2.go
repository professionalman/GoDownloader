package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"downloader/tools/internal/isolated"
)

// A comparison with aria2: both load the same files with the same number of connections, in turn.

const (
	duelSize  = 1 << 30
	minSplit  = 20 << 20 // for both: no part is smaller at the start
	patience  = 30 * time.Minute
	duelPause = 2 * time.Second // lets the PC finish writing the files of the run before
	// seldom is how often this looks at a download. Every look costs GoDownloader processor time, which would count.
	seldom = 50 * time.Millisecond
)

// duel is one download, or several at the same time.
type duel struct {
	name        string
	connections int
	files       int
	size        int64
	with        string // how the server behaves: see serveFiles
	ftp         bool
}

var duels = []duel{
	{"Fast server, 1 connection", 1, 1, duelSize, "", false},
	{"Fast server, 4 connections", 4, 1, duelSize, "", false},
	{"Fast server, 16 connections", 16, 1, duelSize, "", false},
	{"10 MB/s for each of 4 connections", 4, 1, duelSize / 4, "?each=10000000", false},
	{"10 MB/s for each of 16 connections", 16, 1, duelSize, "?each=10000000", false},
	{"One of 4 connections is very slow", 4, 1, duelSize / 4, "?each=20000000&slow=1", false},
	{"Every connection breaks after 20 MB", 4, 1, duelSize / 4, "?each=20000000&drop=20000000", false},
	{"200 small files, 100 ms away", 4, 200, smallSize, "?wait=100ms", false},
	{"FTP, 1 connection", 1, 1, duelSize, "", true},
	{"FTP, 4 connections", 4, 1, duelSize, "", true},
}

// outcome is what one download cost.
type outcome struct{ seconds, processor, memory float64 }

func median(all []outcome) outcome {
	pick := func(f func(outcome) float64) float64 {
		values := make([]float64, len(all))
		for i, v := range all {
			values[i] = f(v)
		}
		return middle(values)
	}
	return outcome{
		seconds:   pick(func(v outcome) float64 { return v.seconds }),
		processor: pick(func(v outcome) float64 { return v.processor }),
		memory:    pick(func(v outcome) float64 { return v.memory }),
	}
}

func (o outcome) line(name string, size int64) string {
	return fmt.Sprintf("  %-13s %7.1f s %8.1f MB/s %7.1f s processor %6.0f MB memory", name, o.seconds, float64(size)/1e6/o.seconds, o.processor, o.memory)
}

// compareWithAria2 loads everything with both programs, or only with GoDownloader when there is no aria2c.
func compareWithAria2(aria2c, allocation string, fights []duel, runs int) error {
	if err := isolated.Environment(); err != nil {
		return err
	}
	root, err := os.MkdirTemp("", "godownloader-perf-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	web, ftp, stopServer, err := startServer()
	if err != nil {
		return err
	}
	defer stopServer()
	cfg := isolated.Config(root)
	c, err := start(root, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = c.close() }()

	for n, d := range fights {
		var ours, theirs []outcome
		size := d.size
		for run := range runs {
			urls := []string{d.name}
			if d.size >= 0 {
				server := web
				if d.ftp {
					server = ftp
				}
				urls = make([]string, d.files)
				for i := range urls {
					urls[i] = fmt.Sprintf("%s/%d/file-%d-%d-%d.bin%s", server, d.size, n, run, i, d.with)
				}
			}
			mine, err := c.load(urls, d)
			if err != nil {
				return fmt.Errorf("%s, GoDownloader: %w", d.name, err)
			}
			ours, size = append(ours, mine.outcome), mine.size
			if aria2c == "" {
				continue
			}
			for i := range urls {
				urls[i] = strings.Replace(urls[i], "/file-", "/other-", 1) // the server treats a file it knows differently
			}
			dir := filepath.Join(root, fmt.Sprintf("aria2-%d-%d", n, run))
			other, err := runAria2(aria2c, allocation, dir, urls, d)
			if err != nil {
				return fmt.Errorf("%s, aria2: %w", d.name, err)
			}
			if err := removeAll(dir); err != nil {
				return err
			}
			if mine.hash != other.hash || mine.size != other.size {
				return fmt.Errorf("%s: the files are different (%d and %d bytes)", d.name, mine.size, other.size)
			}
			theirs = append(theirs, other.outcome)
		}
		a := median(ours)
		fmt.Printf("%s (%.1f MB)\n", d.name, float64(size*int64(d.files))/1e6)
		fmt.Println(a.line("GoDownloader", size*int64(d.files)))
		if theirs != nil {
			b := median(theirs)
			fmt.Println(b.line("aria2", size*int64(d.files)))
			fmt.Printf("  GoDownloader needs %.0f %% of the time of aria2\n", a.seconds/b.seconds*100)
		}
	}
	return nil
}

type loaded struct {
	outcome
	size int64
	hash string
}

// load uses the core that the window uses, with its database.
func (c *running) load(urls []string, d duel) (loaded, error) {
	time.Sleep(duelPause)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	peak, cpu, begin := watchMemory(privateMemory), cpuTime(), time.Now()
	ids, err := c.add(ctx, d.connections, urls...)
	if err == nil {
		err = c.finish(ctx, ids, d.size, patience, seldom)
	}
	l := loaded{outcome: outcome{time.Since(begin).Seconds(), (cpuTime() - cpu).Seconds(), peak() / (1 << 20)}}
	if err != nil {
		return l, err
	}
	j, err := c.core.Manager().Get(ctx, ids[0])
	if err != nil {
		return l, err
	}
	if l.size, l.hash, err = fingerprint(j.FinalPath, d); err != nil {
		return l, err
	}
	return l, c.remove(ctx, ids)
}

func runAria2(exe, allocation, dir string, urls []string, d duel) (loaded, error) {
	time.Sleep(duelPause)
	n := strconv.Itoa(d.connections)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--no-conf", "--dir", dir, "--input-file", "-",
		"--split", n, "--max-connection-per-server", n, "--min-split-size", strconv.Itoa(minSplit),
		"--max-concurrent-downloads", strconv.Itoa(atOnce),
		"--file-allocation", allocation,
		"--summary-interval", "0", "--console-log-level", "error", "--download-result", "hide", "--remote-time=false")
	cmd.Stdin = strings.NewReader(strings.Join(urls, "\n"))
	var said strings.Builder
	cmd.Stdout, cmd.Stderr = &said, &said
	begin := time.Now()
	if err := cmd.Start(); err != nil {
		return loaded{}, err
	}
	memory, done := privateMemoryOf(cmd.Process.Pid)
	peak := watchMemory(memory)
	err := cmd.Wait()
	l := loaded{outcome: outcome{time.Since(begin).Seconds(), (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds(), peak() / (1 << 20)}}
	done()
	if err != nil {
		return l, fmt.Errorf("%w: %s", err, said.String())
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return l, err
	}
	// Its own files can stay behind when a virus scanner was reading them.
	files = slices.DeleteFunc(files, func(f os.DirEntry) bool { return strings.Contains(filepath.Ext(f.Name()), ".aria2") })
	if len(files) != len(urls) {
		return l, fmt.Errorf("%d files instead of %d: %v\n%s", len(files), len(urls), files[:min(len(files), 5)], said.String())
	}
	l.size, l.hash, err = fingerprint(filepath.Join(dir, files[0].Name()), d)
	return l, err
}

// removeAll waits for a virus scanner that is still reading the files.
func removeAll(dir string) error {
	deadline := time.Now().Add(time.Minute)
	for {
		err := os.RemoveAll(dir)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// fingerprint returns size and hash of the first file. The hash is for files from the internet: the local ones are all alike.
func fingerprint(path string, d duel) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	if d.size >= 0 {
		if info.Size() != d.size {
			return 0, "", errors.New("the file is not complete")
		}
		return info.Size(), "", nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return 0, "", err
	}
	return info.Size(), fmt.Sprintf("%x", h.Sum(nil)), nil
}
