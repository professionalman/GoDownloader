package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/toast"
)

// notifierTest is a running notifier whose notifications arrive in shown.
type notifierTest struct {
	*notifier
	events  chan job.Event
	shown   chan toast.Toast
	actions chan string
	looks   bool // only changed between two events that are waited for
}

func newNotifierTest(t *testing.T) *notifierTest {
	n := &notifierTest{events: make(chan job.Event), shown: make(chan toast.Toast, 10), actions: make(chan string, 10)}
	n.notifier = newNotifier(func() bool { return n.looks },
		func(t toast.Toast) error { n.shown <- t; return nil },
		func(time.Duration) error { n.actions <- "clear"; return errors.New("Windows is busy") },
		func() { n.actions <- "window" }, func(id string) { n.actions <- "file of " + id })
	n.delay = 50 * time.Millisecond
	n.wanted.Store(true)
	go n.Run(t.Context(), n.events)
	return n
}

func (n *notifierTest) send(id string, status ...job.JobStatus) {
	for _, s := range status {
		e := job.Event{Type: job.EventJobUpdated, Job: job.Job{ID: id, Name: id + ".zip", Status: s}}
		if s == job.StatusFailed {
			e.Job.Error = "the server said no"
		}
		n.events <- e
	}
}

// expect waits for one notification with this title and text, and for nothing when title is "".
func (n *notifierTest) expect(t *testing.T, title, text string) toast.Toast {
	t.Helper()
	limit := 10 * time.Second
	if title == "" {
		limit = 200 * time.Millisecond
	}
	select {
	case got := <-n.shown:
		if got.Title != title || got.Text != text {
			t.Errorf("the notification is %q %q, want %q %q", got.Title, got.Text, title, text)
		}
		return got
	case <-time.After(limit):
		if title != "" {
			t.Errorf("no notification, want %q", title)
		}
	}
	return toast.Toast{}
}

func TestNotificationAboutOneDownload(t *testing.T) {
	n := newNotifierTest(t)
	n.send("a", job.StatusQueued, job.StatusDownloading, job.StatusCompleted, job.StatusCompleted)
	got := n.expect(t, "Download finished", "a.zip")
	if got.Button != "Show in folder" {
		t.Errorf("the button is %q", got.Button)
	}
	for button, want := range map[bool]string{true: "file of a", false: "window"} {
		if got.Clicked(button); <-n.actions != want {
			t.Errorf("a click (button: %v) does not show the %s", button, want)
		}
	}
	n.expect(t, "", "")
	n.send("b", job.StatusDownloading, job.StatusFailed)
	got = n.expect(t, "Download stopped", "b.zip\nthe server said no")
	if got.Clicked(false); got.Button != "" || <-n.actions != "window" {
		t.Errorf("the button is %q", got.Button)
	}
}

// A download that the browser keeps after all is deleted at once. The user has never heard of it.
func TestNoNotificationAboutADeletedDownload(t *testing.T) {
	n := newNotifierTest(t)
	remove := func(id string) { n.events <- job.Event{Type: job.EventJobDeleted, Job: job.Job{ID: id}} }
	n.send("a", job.StatusFailed)
	remove("a")
	n.expect(t, "", "")
	n.send("b", job.StatusFailed)
	n.send("c", job.StatusCompleted)
	remove("b")
	n.expect(t, "Download finished", "c.zip")
}

func TestNotificationAboutManyDownloads(t *testing.T) {
	n := newNotifierTest(t)
	for i := range 5 {
		n.send(fmt.Sprint(i), job.StatusCompleted)
	}
	n.expect(t, "5 downloads finished", "0.zip\n1.zip\n2.zip\nand 2 more")
	n.send("a", job.StatusCompleted)
	n.send("b", job.StatusFailed)
	n.expect(t, "1 finished, 1 stopped", "b.zip\na.zip")
	n.send("c", job.StatusFailed)
	n.send("d", job.StatusFailed)
	n.expect(t, "2 downloads stopped", "c.zip\nd.zip")
}

func TestNotificationAboutATorrent(t *testing.T) {
	n := newNotifierTest(t)
	n.send("new", job.StatusDownloading, job.StatusSeeding, job.StatusCompleted)
	n.expect(t, "Download finished", "new.zip")
	n.send("old", job.StatusSeeding, job.StatusCompleted) // it was finished before the program started
	n.expect(t, "", "")
}

func TestNoNotification(t *testing.T) {
	n := newNotifierTest(t)
	n.send("paused", job.StatusDownloading, job.StatusPaused)
	n.send("cancelled", job.StatusDownloading, job.StatusCancelled)
	n.expect(t, "", "")
	n.wanted.Store(false)
	n.send("unwanted", job.StatusCompleted)
	n.expect(t, "", "")
	n.wanted.Store(true)
	n.looks = true
	n.send("seen", job.StatusCompleted)
	n.expect(t, "", "")
}

func TestNotificationsGoWithTheProgram(t *testing.T) {
	n := newNotifierTest(t)
	n.send("a", job.StatusCompleted)
	n.expect(t, "Download finished", "a.zip")
	n.Close()
	n.send("b", job.StatusCompleted)
	if got := <-n.actions; got != "clear" {
		t.Errorf("the end of the program does %q", got)
	}
	n.expect(t, "", "")
	(*notifier)(nil).Close() // Windows did not accept notifications
}
