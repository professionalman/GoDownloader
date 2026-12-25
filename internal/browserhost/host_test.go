package browserhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func hostForTest(t *testing.T) Host {
	return Host{
		DataRoot: t.TempDir(), Version: "1.2.3",
		Updating: func() bool { return false },
		Start: func() (<-chan int, error) {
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
	broken.Start = func() (<-chan int, error) {
		starts++
		exited := make(chan int, 1)
		exited <- 1
		return exited, nil
	}
	if resp := ask(t, broken, Origin, addMessage); resp.OK || resp.Error == "" || starts != 1 {
		t.Errorf("after a failed start: %+v, %d starts", resp, starts)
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
