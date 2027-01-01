package browserhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func hostForTest(t *testing.T) Host {
	return Host{
		DataRoot: t.TempDir(), Version: "1.2.3",
		Updating: func() bool { return false },
		Start: func(bool) (<-chan int, error) {
			t.Error("GoDownloader was started")
			return nil, errors.New("not in this test")
		},
	}
}

// ask runs the host the way a browser does and returns its only answer.
func ask(t *testing.T, h Host, origin, message string) Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var in, out bytes.Buffer
	if err := writeMessage(&in, json.RawMessage(message)); err != nil {
		t.Fatal(err)
	}
	if err := h.Run(ctx, []string{origin, "--parent-window=0"}, &in, &out); err != nil {
		t.Fatal(err)
	}
	return readAnswer(t, &out)
}

func readAnswer(t *testing.T, out *bytes.Buffer) Response {
	t.Helper()
	data, err := readMessage(out)
	if err != nil || out.Len() != 0 {
		t.Fatalf("answer %q, %v, and %d bytes more", data, err, out.Len())
	}
	var resp Response
	if err := json.Unmarshal(data, &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

const addMessage = `{"v":1,"type":"add","kind":"link","url":"https://example.com/a.zip"}`

func TestHost_RefusesOtherExtensions(t *testing.T) {
	for _, origin := range []string{"chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/", strings.TrimSuffix(Origin, "/"), Origin + "x"} {
		if !IsHostCall([]string{origin}) {
			t.Errorf("%s: not recognised as a call of a browser", origin)
		}
		if resp := ask(t, hostForTest(t), origin, addMessage); resp.OK || resp.Error == "" {
			t.Errorf("%s: %+v", origin, resp)
		}
	}
}

func TestHost_WhenGoDownloaderIsClosed(t *testing.T) {
	// The popup of the extension asks for the state. That must not start anything.
	if resp := ask(t, hostForTest(t), Origin, `{"v":1,"type":"ping"}`); !resp.OK || resp.App != "1.2.3" || resp.Running {
		t.Errorf("ping: %+v", resp)
	}
	if resp := ask(t, hostForTest(t), Origin, `{"v":1,"type":"add","kind":"link","url":"file:///C:/a"}`); resp.Error != errAddressScheme.Error() {
		t.Errorf("invalid address: %+v", resp)
	}
	updating := hostForTest(t)
	updating.Updating = func() bool { return true }
	if resp := ask(t, updating, Origin, addMessage); resp.OK || !strings.Contains(resp.Error, "being updated") {
		t.Errorf("during an update: %+v", resp)
	}
	// It showed the user what is wrong, and a second start would show it again.
	starts := 0
	broken := hostForTest(t)
	broken.Start = func(bool) (<-chan int, error) {
		starts++
		exited := make(chan int, 1)
		exited <- 1
		return exited, nil
	}
	if resp := ask(t, broken, Origin, addMessage); resp.OK || resp.Error == "" || starts != 1 {
		t.Errorf("after a failed start: %+v, %d starts", resp, starts)
	}
}

func takeMessage(until time.Time) string {
	return fmt.Sprintf(`{"v":1,"type":"take","id":"1","url":"https://example.com/a.zip","size":5,"until":%d}`, until.UnixMilli())
}

func TestHost_TakeoverWhileGoDownloaderIsClosed(t *testing.T) {
	updating := hostForTest(t)
	updating.Updating = func() bool { return true }
	if resp := ask(t, updating, Origin, takeMessage(time.Now().Add(time.Minute))); resp.OK {
		t.Errorf("during an update: %+v", resp)
	}
	// There is nothing to give back, so nothing is started.
	if resp := ask(t, hostForTest(t), Origin, `{"v":1,"type":"drop","id":"1"}`); !resp.OK {
		t.Errorf("drop: %+v", resp)
	}
	// It starts without messages for the user, and the browser does not wait for a slow start.
	slow := hostForTest(t)
	quiet := false
	slow.Start = func(q bool) (<-chan int, error) {
		quiet = q
		return make(chan int), nil
	}
	begun := time.Now()
	var in, out bytes.Buffer
	if err := writeMessage(&in, json.RawMessage(takeMessage(begun.Add(100*time.Millisecond)))); err != nil {
		t.Fatal(err)
	}
	if err := slow.Run(t.Context(), []string{Origin}, &in, &out); err == nil || out.Len() != 0 || !quiet {
		t.Errorf("a slow start: %v, answer %q, quiet %v", err, out.Bytes(), quiet)
	}
	if waited := time.Since(begun); waited > HostTimeout/2 {
		t.Errorf("waited %s", waited)
	}
}

func TestHost_EndsWhenTheBrowserSendsNothing(t *testing.T) {
	in, _ := io.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	if err := hostForTest(t).Run(ctx, []string{Origin}, in, &out); err != nil {
		t.Fatal(err)
	}
	if resp := readAnswer(t, &out); resp.OK || resp.Error == "" {
		t.Fatalf("%+v", resp)
	}
}
