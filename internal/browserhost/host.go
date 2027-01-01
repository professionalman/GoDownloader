package browserhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// HostTimeout is how long a host process lives at most. It includes the start of GoDownloader on a slow PC.
const HostTimeout = 25 * time.Second

// answerTime is how long after the deadline of a TypeTake the host still waits for the answer. The extension waits a
// little longer (GIVE_UP_AFTER in extension/shared.js).
const answerTime = 1500 * time.Millisecond

var (
	errNotRunning = errors.New("GoDownloader is not running")
	errNotTrusted = errors.New("the pipe does not belong to GoDownloader")
)

// IsHostCall reports whether a browser started the program: it passes the origin of the extension as first argument.
func IsHostCall(args []string) bool {
	return len(args) > 0 && strings.HasPrefix(args[0], "chrome-extension://")
}

// Host answers one message of the extension.
type Host struct {
	DataRoot string // of the GoDownloader to talk to
	Version  string
	Updating func() bool // whether an update is being installed, which a start would disturb
	// Start starts GoDownloader without showing its window. The channel receives the exit code when it ends. With quiet,
	// the user is not told when that fails: nobody has asked for GoDownloader.
	Start func(quiet bool) (exited <-chan int, err error)
}

// Run reads one message from in and writes one answer to out.
func (h Host) Run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	resp, err := h.answer(ctx, args, in)
	if err != nil {
		return err
	}
	return writeMessage(out, resp)
}

// answer returns an error when it is not known whether a download was taken over. Without an answer, the extension sends
// TypeDrop.
func (h Host) answer(ctx context.Context, args []string, in io.Reader) (Response, error) {
	// The browser checks this too, against the file Integration writes.
	if len(args) == 0 || args[0] != Origin {
		return failure("This browser extension may not use GoDownloader."), nil
	}
	req, err := receive(ctx, in)
	if err != nil {
		return failure(err.Error()), nil
	}
	if req.Type == TypeTake {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, req.Deadline().Add(answerTime))
		defer cancel()
	}
	resp, err := exchange(ctx, h.DataRoot, req)
	if errors.Is(err, errNotRunning) {
		if req.Type == TypePing || req.Type == TypeDrop {
			return Response{OK: true, App: h.Version}, nil
		}
		if h.Updating() {
			return failure("GoDownloader is being updated. Try again in a few minutes."), nil
		}
		resp, err = h.startAndExchange(ctx, req)
	}
	switch {
	case errors.Is(err, errNotTrusted):
		return failure("Another program or user of this PC blocks the connection to GoDownloader. Restart the PC, then try again."), nil
	case err != nil && req.Type == TypeTake && !errors.Is(err, errNotRunning):
		return Response{}, err
	case err != nil:
		return failure("GoDownloader does not answer. Open GoDownloader, look whether the download is there, and try again if not."), nil
	}
	return resp, nil
}

// receive reads the request. A caller that sends nothing must not keep the process alive.
func receive(ctx context.Context, in io.Reader) (Request, error) {
	type result struct {
		req Request
		err error
	}
	done := make(chan result, 1)
	go func() {
		data, err := readMessage(in)
		if err != nil {
			done <- result{err: errNotUnderstood}
			return
		}
		req, err := parseRequest(data)
		done <- result{req, err}
	}()
	select {
	case r := <-done:
		return r.req, r.err
	case <-ctx.Done():
		return Request{}, errNotUnderstood
	}
}

// startAndExchange starts GoDownloader and passes the request on as soon as it listens.
func (h Host) startAndExchange(ctx context.Context, req Request) (Response, error) {
	quiet := req.Type == TypeTake
	exited, err := h.Start(quiet)
	if err != nil {
		return Response{}, err
	}
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	var startAgain <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return Response{}, ctx.Err()
		case code := <-exited:
			if code != 0 {
				return Response{}, errNotRunning // it told the user why
			}
			// Another copy was still running and got the start. When that copy was just closing, a new one is needed.
			startAgain = time.After(3 * time.Second)
		case <-startAgain:
			if exited, err = h.Start(quiet); err != nil {
				return Response{}, err
			}
		case <-poll.C:
			if resp, err := exchange(ctx, h.DataRoot, req); !errors.Is(err, errNotRunning) {
				return resp, err
			}
		}
	}
}

// exchange sends a request to the running GoDownloader and returns its answer.
func exchange(ctx context.Context, dataRoot string, req Request) (Response, error) {
	conn, err := dial(ctx, dataRoot)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	if err := writeMessage(conn, req); err != nil {
		return Response{}, err
	}
	data, err := readMessage(conn)
	if err != nil {
		return Response{}, err
	}
	var resp Response
	return resp, json.Unmarshal(data, &resp)
}
