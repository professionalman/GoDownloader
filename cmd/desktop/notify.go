package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"downloader/build"
	"downloader/internal/app"
	"downloader/internal/job"
	"downloader/internal/toast"
)

// notifyDelay is how long ended downloads are collected, because many small ones can end at once.
const notifyDelay = 3 * time.Second

// namesShown is how many downloads one notification names.
const namesShown = 3

// clearLimit is how long the end of the program may wait for Windows to remove the notifications.
const clearLimit = time.Second

// notifier tells the user with notifications of Windows how downloads ended, while the user does not look at the window.
type notifier struct {
	wanted   atomic.Bool
	looking  func() bool // the user looks at the window
	show     func(toast.Toast) error
	clear    func(limit time.Duration) error // removes what was shown
	open     func()                          // shows the window
	showFile func(id string)                 // shows the file of a download in its folder
	delay    time.Duration

	// Only used by Run.
	status map[string]job.JobStatus // of the downloads that changed since the start
}

// notifyAboutDownloads shows notifications about the downloads of core until the program ends. It returns nil when Windows
// does not accept any.
func notifyAboutDownloads(core *app.App, dataRoot string, lifecycle *DesktopLifecycle, showFile func(id string) error) *notifier {
	icon := filepath.Join(dataRoot, "notification-icon.png") // Windows wants a file
	if err := os.WriteFile(icon, build.AppIcon, 0o600); err != nil {
		log.Printf("Desktop: notifications have no icon: %v", err)
	}
	windows, err := toast.New(toast.App{ID: "GoDownloader", Name: "GoDownloader", Icon: icon})
	if err != nil {
		log.Printf("Desktop: no notifications: %v", err)
		return nil
	}
	n := newNotifier(lifecycle.UserLooks, windows.Show, windows.Clear, lifecycle.ShowMainWindow, func(id string) {
		if err := showFile(id); err != nil {
			lifecycle.ShowMainWindow() // it was moved or deleted
		}
	})
	wanted, err := core.Settings().Notifications(context.Background())
	n.wanted.Store(wanted || err != nil)
	go n.Run(context.Background(), core.EventBus().Subscribe())
	return n
}

func newNotifier(looking func() bool, show func(toast.Toast) error, clear func(time.Duration) error, open func(), showFile func(id string)) *notifier {
	return &notifier{looking: looking, show: show, clear: clear, open: open, showFile: showFile, delay: notifyDelay, status: map[string]job.JobStatus{}}
}

// Close removes the notifications when the program ends, because nothing would answer a click on them.
func (n *notifier) Close() {
	if n == nil {
		return
	}
	n.wanted.Store(false)
	if err := n.clear(clearLimit); err != nil {
		log.Printf("Desktop: the notifications were not removed: %v", err)
	}
}

// Run tells the user about events until ctx or events end.
func (n *notifier) Run(ctx context.Context, events <-chan job.Event) {
	var ended []job.Job // not told yet
	var due <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-events:
			if !ok {
				return
			}
			if e.Type == job.EventJobDeleted { // for example one that is left to the browser after all
				ended = slices.DeleteFunc(ended, func(j job.Job) bool { return j.ID == e.Job.ID })
			}
			if !n.ends(e) {
				continue
			}
			if ended = append(ended, e.Job); due == nil {
				due = time.After(n.delay)
			}
		case <-due:
			if len(ended) > 0 {
				go n.tell(ended) // events are lost when nobody takes them
			}
			ended, due = nil, nil
		}
	}
}

func (n *notifier) tell(ended []job.Job) {
	if !n.wanted.Load() || n.looking() {
		return
	}
	if err := n.show(n.notification(ended)); err != nil && !errors.Is(err, toast.ErrSwitchedOff) {
		log.Printf("Desktop: no notification about %d downloads: %v", len(ended), err)
	}
}

// ends reports whether e is the end of a download. A torrent has ended when its files are there, not when sharing ends.
func (n *notifier) ends(e job.Event) bool {
	id := e.Job.ID
	if e.Type == job.EventJobDeleted {
		delete(n.status, id)
		return false
	}
	before, known := n.status[id]
	if id == "" || e.Job.Status == "" || known && before == e.Job.Status {
		return false
	}
	n.status[id] = e.Job.Status
	switch e.Job.Status {
	case job.StatusCompleted:
		return before != job.StatusSeeding
	case job.StatusSeeding:
		return before == job.StatusDownloading || before == job.StatusProcessing // otherwise it goes on after a start
	case job.StatusFailed:
		return true
	case job.StatusPaused:
		return e.Job.Error != "" // not by the user
	}
	return false
}

func (n *notifier) notification(ended []job.Job) toast.Toast {
	var finished, stopped []string
	for _, j := range ended {
		if name := j.Name; j.Status == job.StatusCompleted || j.Status == job.StatusSeeding {
			finished = append(finished, name)
		} else {
			stopped = append(stopped, name)
		}
	}
	t := toast.Toast{Clicked: func(bool) { n.open() }}
	if len(ended) == 1 {
		j := ended[0]
		if len(stopped) == 1 {
			t.Title, t.Text = "Download stopped", j.Name+"\n"+j.Error
			return t
		}
		t.Title, t.Text, t.Button = "Download finished", j.Name, "Show in folder"
		t.Clicked = func(button bool) {
			if button {
				n.showFile(j.ID)
			} else {
				n.open()
			}
		}
		return t
	}
	switch {
	case len(stopped) == 0:
		t.Title = fmt.Sprintf("%d downloads finished", len(finished))
	case len(finished) == 0:
		t.Title = fmt.Sprintf("%d downloads stopped", len(stopped))
	default:
		t.Title = fmt.Sprintf("%d finished, %d stopped", len(finished), len(stopped))
	}
	names := append(stopped, finished...) // what needs attention first
	if more := len(names) - namesShown; more > 0 {
		names = append(names[:namesShown:namesShown], fmt.Sprintf("and %d more", more))
	}
	t.Text = strings.Join(names, "\n")
	return t
}
