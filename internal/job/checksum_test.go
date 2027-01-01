package job_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
)

// Checksums of "abc", as the standards of the algorithms give them, and one of another file.
const (
	abcMD5     = "900150983cd24fb0d6963f7d28e17f72"
	abcSHA1    = "a9993e364706816aba3e25717850c26c9cd0d89d"
	abcSHA256  = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	abcSHA384  = "cb00753f45a35e8bb5a03d699ac65007272c32ab0eded1631a8b605a43ff5bed8086072ba1e7cc2358baeca134c825a7"
	abcSHA512  = "ddaf35a193617abacc417349ae20413112e6fa4e89a97ea20a9eeee64b55d39a2192992a274fc1a836ba3c23a3feebbd454d4423643ce80e2a9ac94fa54ca49f"
	otherMD5   = "d41d8cd98f00b204e9800998ecf8427e"
	otherSHA2  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	otherSHA2b = "01ba4719c80b6fe911b091a7c05124b64eeece964e09c058ef8f9805daca546b"
)

func finishedDownload(t *testing.T) (*job.Manager, *job.Job, func(*job.Job)) {
	t.Helper()
	manager, jobs, _, _ := setupStateSyncTest(t)
	dir := t.TempDir()
	j := &job.Job{ID: "done", Name: "setup (1).exe", Source: "https://example.com/files/setup.exe?token=1", Type: job.TypeDownload,
		Status: job.StatusCompleted, Priority: job.JobPriorityNormal, DestinationDir: dir, FinalPath: filepath.Join(dir, "setup (1).exe"),
		CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := os.WriteFile(j.FinalPath, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return manager, j, func(j *job.Job) {
		if err := jobs.Update(context.Background(), j); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCompareChecksum(t *testing.T) {
	manager, _, _ := finishedDownload(t)
	const (
		notOne   = "This is not a checksum. Copy the MD5, SHA-1, SHA-256 or SHA-512 value from the website."
		several  = "There are checksums of several files. Copy only the one of this file."
		otherOne = "This kind of checksum is not supported. Use MD5, SHA-1, SHA-256, SHA-384 or SHA-512, without other text."
	)
	for name, c := range map[string]struct {
		text      string
		algorithm string
		checksum  string // of the file
		differs   bool
		err       string
	}{
		"MD5":     {text: abcMD5, algorithm: "MD5", checksum: abcMD5},
		"SHA-1":   {text: abcSHA1, algorithm: "SHA-1", checksum: abcSHA1},
		"SHA-256": {text: abcSHA256, algorithm: "SHA-256", checksum: abcSHA256},
		"SHA-384": {text: abcSHA384, algorithm: "SHA-384", checksum: abcSHA384},
		"SHA-512": {text: abcSHA512, algorithm: "SHA-512", checksum: abcSHA512},

		"another file":         {text: otherSHA2, algorithm: "SHA-256", checksum: abcSHA256, differs: true},
		"another file, MD5":    {text: otherMD5, algorithm: "MD5", checksum: abcMD5, differs: true},
		"capitals and spaces":  {text: "  " + strings.ToUpper(abcSHA256) + "\r\n", algorithm: "SHA-256", checksum: abcSHA256},
		"begins with 256":      {text: "sha512-256" + abcSHA512[3:], algorithm: "SHA-512", checksum: abcSHA512, differs: true},
		"with its kind":        {text: "sha384:" + abcSHA384, algorithm: "SHA-384", checksum: abcSHA384},
		"in groups":            {text: "BA7816BF 8F01CFEA 414140DE 5DAE2223\nB00361A3 96177A9C B410FF61 F20015AD", algorithm: "SHA-256", checksum: abcSHA256},
		"bytes with colons":    {text: "90:01:50:98:3c:d2:4f:b0:d6:96:3f:7d:28:e1:7f:72", algorithm: "MD5", checksum: abcMD5},
		"strongest of several": {text: "MD5: " + abcMD5 + "\nSHA-512: " + abcSHA512 + "\nSHA-1: " + abcSHA1, algorithm: "SHA-512", checksum: abcSHA512},
		"strongest is wrong":   {text: abcMD5 + "\n" + otherSHA2, algorithm: "SHA-256", checksum: abcSHA256, differs: true},
		"the same twice":       {text: abcMD5 + "\n" + abcMD5, algorithm: "MD5", checksum: abcMD5},

		"list with the name of the link": {text: otherSHA2 + " *setup.exe.sig\n" + abcSHA256 + " *setup.exe\n" + otherSHA2b + " *my-setup.exe\n",
			algorithm: "SHA-256", checksum: abcSHA256},
		"list with the name here":  {text: otherSHA2 + "  a.exe\n" + abcSHA256 + "  Setup (1).EXE\n", algorithm: "SHA-256", checksum: abcSHA256},
		"list with folders":        {text: otherSHA2 + "  ./a.exe\n" + abcSHA256 + "  ./win/setup.exe\n", algorithm: "SHA-256", checksum: abcSHA256},
		"list with names in front": {text: "SHA256 (a.exe) = " + otherSHA2 + "\nSHA256 (setup.exe) = " + abcSHA256, algorithm: "SHA-256", checksum: abcSHA256},
		"list with a wrong one":    {text: abcSHA256 + " *a.exe\n" + otherSHA2 + " *setup.exe", algorithm: "SHA-256", checksum: abcSHA256, differs: true},
		"list without this file":   {text: otherSHA2 + "  a.exe\n" + abcSHA256 + "  b.exe\n", err: several},

		"nothing":           {text: " ", err: notOne},
		"a word":            {text: "abc", err: notOne},
		"one digit missing": {text: abcSHA256[1:], err: notOne},
		"CRC32":             {text: "352441c2", err: notOne},
		"SHA-3":             {text: "SHA3-256: " + otherSHA2, err: otherOne},
		"BLAKE2":            {text: "blake2b " + abcSHA512, err: otherOne},
		"SHA-512/256":       {text: "SHA-512/256: " + otherSHA2, err: otherOne},
		"RIPEMD-160":        {text: "RIPEMD-160: " + abcSHA1, err: otherOne},
		"RMD160":            {text: "RMD160 (abc.txt) = " + abcSHA1, err: otherOne},
		"Whirlpool":         {text: "Whirlpool: " + abcSHA512, err: otherOne},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := manager.CompareChecksum(context.Background(), "done", c.text)
			if c.err != "" {
				if appErr := (*job.AppError)(nil); !errors.As(err, &appErr) || appErr.Code != job.ErrInvalidRequest || appErr.Message != c.err {
					t.Fatalf("the error is %v, want %q", err, c.err)
				}
				return
			}
			if want := (job.ChecksumResult{Algorithm: c.algorithm, Checksum: c.checksum, Matches: !c.differs}); err != nil || *got != want {
				t.Fatalf("got %+v (%v), want %+v", got, err, want)
			}
		})
	}
}

func TestCompareChecksumWithoutAFile(t *testing.T) {
	ctx := context.Background()
	manager, j, save := finishedDownload(t)
	stopped, stop := context.WithCancel(ctx)
	stop()
	if _, err := manager.CompareChecksum(stopped, "done", abcMD5); err == nil {
		t.Error("it did not stop")
	}

	fails := func(id, code, message string) {
		t.Helper()
		_, err := manager.CompareChecksum(ctx, id, abcMD5)
		if appErr := (*job.AppError)(nil); !errors.As(err, &appErr) || appErr.Code != code || (message != "" && appErr.Message != message) {
			t.Errorf("the error is %v, want %s %q", err, code, message)
		}
	}
	fails("missing", job.ErrJobNotFound, "")
	if err := os.Remove(j.FinalPath); err != nil {
		t.Fatal(err)
	}
	fails("done", job.ErrStorageError, "The file is no longer in "+j.DestinationDir+".")
	if err := os.Mkdir(j.FinalPath, 0o700); err != nil {
		t.Fatal(err)
	}
	fails("done", job.ErrStorageError, "The file could not be read. Close programs that use it and try again.")

	const unfinished = "Only the file of a finished download can be compared."
	j.Status = job.StatusPaused
	save(j)
	fails("done", job.ErrInvalidJobState, unfinished)
	j.Status, j.Type = job.StatusCompleted, job.TypeTorrent
	save(j)
	fails("done", job.ErrInvalidJobState, unfinished)
	j.Type, j.FinalPath = job.TypeDownload, ""
	save(j)
	fails("done", job.ErrInvalidJobState, unfinished)
}
