package job

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// ChecksumResult tells whether a finished file has the checksum that was given for it.
type ChecksumResult struct {
	Algorithm string `json:"algorithm"` // for example "SHA-256"
	Checksum  string `json:"checksum"`  // of the file
	Matches   bool   `json:"matches"`
}

type checksumAlgorithm struct {
	name string
	size int // of a checksum in bytes, which tells them apart
	new  func() hash.Hash
}

// From weak to strong. MD5 and SHA-1 still reveal a damaged file, and many websites give nothing else.
var checksumAlgorithms = []checksumAlgorithm{
	{"MD5", md5.Size, md5.New},
	{"SHA-1", sha1.Size, sha1.New},
	{"SHA-256", sha256.Size, sha256.New},
	{"SHA-384", sha512.Size384, sha512.New384},
	{"SHA-512", sha512.Size, sha512.New},
}

// CompareChecksum compares the finished file of a download with the checksum in text, which comes from a website.
func (m *Manager) CompareChecksum(ctx context.Context, id, text string) (*ChecksumResult, error) {
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}
	if j.Type != TypeDownload || j.Status != StatusCompleted || j.FinalPath == "" {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "Only the file of a finished download can be compared."}
	}
	names := []string{filepath.Base(j.FinalPath)}
	if u, err := url.Parse(j.Source); err == nil && strings.Trim(u.Path, "/") != "" {
		names = append(names, path.Base(u.Path)) // the file is called differently here when its name was taken
	}
	algorithm, want, err := parseChecksum(text, names)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(j.FinalPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, &AppError{Code: ErrStorageError, Message: "The file is no longer in " + filepath.Dir(j.FinalPath) + "."}
	}
	sum := algorithm.new()
	if err == nil {
		defer f.Close()
		_, err = io.CopyBuffer(sum, contextReader{ctx, f}, make([]byte, 1<<20))
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		log.Printf("CompareChecksum: job %s: %v", id, err)
		return nil, &AppError{Code: ErrStorageError, Message: "The file could not be read. Close programs that use it and try again."}
	}
	got := sum.Sum(nil)
	return &ChecksumResult{Algorithm: algorithm.name, Checksum: hex.EncodeToString(got), Matches: bytes.Equal(got, want)}, nil
}

var (
	hexDigits = regexp.MustCompile(`\b[0-9A-Fa-f]+\b`)
	// Their checksums are as long as those of SHA-1 or SHA-2.
	otherAlgorithm = regexp.MustCompile(`(?i)blake|b[23]sum|keccak|sha-?3([^0-9]|$)|sha-?512[/_-](224|256)([^0-9a-z]|$)|ripemd|rmd-?160|whirlpool`)
	betweenDigits  = regexp.MustCompile(`[\s:-]+`)
)

// parseChecksum finds the checksum of a file in text. This is either only the checksum, or a list with the checksums of
// several files, from which the one next to a name of names counts.
func parseChecksum(text string, names []string) (checksumAlgorithm, []byte, error) {
	fail := func(message string) (checksumAlgorithm, []byte, error) {
		return checksumAlgorithm{}, nil, &AppError{Code: ErrInvalidRequest, Message: message}
	}
	if otherAlgorithm.MatchString(text) {
		return fail("This kind of checksum is not supported. Use MD5, SHA-1, SHA-256, SHA-384 or SHA-512, without other text.")
	}
	var all, named [][]byte
	for line := range strings.Lines(text) {
		found := checksumsIn(line)
		all = append(all, found...)
		if slices.ContainsFunc(names, func(name string) bool { return mentions(line, name) }) {
			named = append(named, found...)
		}
	}
	if len(named) > 0 {
		all = named
	}
	if len(all) == 0 {
		all = checksumsIn(betweenDigits.ReplaceAllString(text, "")) // written in groups or over several lines
	}
	if len(all) == 0 {
		return fail("This is not a checksum. Copy the MD5, SHA-1, SHA-256 or SHA-512 value from the website.")
	}

	strongest := slices.MaxFunc(all, func(a, b []byte) int { return len(a) - len(b) })
	for _, sum := range all {
		if len(sum) == len(strongest) && !bytes.Equal(sum, strongest) {
			return fail("There are checksums of several files. Copy only the one of this file.")
		}
	}
	i := slices.IndexFunc(checksumAlgorithms, func(a checksumAlgorithm) bool { return a.size == len(strongest) })
	return checksumAlgorithms[i], strongest, nil
}

func checksumsIn(text string) [][]byte {
	var found [][]byte
	for _, digits := range hexDigits.FindAllString(text, -1) {
		sum, err := hex.DecodeString(digits)
		if err == nil && slices.ContainsFunc(checksumAlgorithms, func(a checksumAlgorithm) bool { return a.size == len(sum) }) {
			found = append(found, sum)
		}
	}
	return found
}

// mentions reports whether line of a list of checksums is about the file called name: "<checksum> *name" or
// "SHA256 (name) = <checksum>". A longer name that contains this one does not count.
func mentions(line, name string) bool {
	isEnd := func(c byte) bool { return strings.IndexByte(" \t\r\n*()/\\:=,;\"'", c) >= 0 }
	line, name = strings.ToLower(line), strings.ToLower(name)
	for from := 0; ; {
		i := strings.Index(line[from:], name)
		if i < 0 {
			return false
		}
		begin, end := from+i, from+i+len(name)
		if (begin == 0 || isEnd(line[begin-1])) && (end == len(line) || isEnd(line[end])) {
			return true
		}
		from = begin + 1
	}
}

// contextReader reads from r until ctx ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
