package main

import (
	"context"
	"log"
	"sync"
	"time"

	"downloader/internal/app"
	"downloader/internal/job"
	"downloader/internal/power"
)

const (
	// shutdownCalm is how long nothing may happen before the downloads count as finished.
	shutdownCalm = 5 * time.Second
	// shutdownWarning is how long the user can still stop the shutdown.
	shutdownWarning = 60 * time.Second
	// shutdownEvent tells the window that the plan has changed.
	shutdownEvent = "godownloader.shutdown"
)

// ShutdownPlan is whether the PC shuts down when all downloads are finished.
type ShutdownPlan struct {
	Enabled bool `json:"enabled"`
	// SecondsLeft is how long the user can still stop it. 0 while something is still downloaded.
	SecondsLeft int `json:"secondsLeft"`
	// Problem is why the last shutdown did not work.
	Problem string `json:"problem,omitempty"`
}

// shutdownPlanner shuts the PC down once, when all downloads are finished. The wish ends with the program.
type shutdownPlanner struct {
	activity func(context.Context) (job.Activity, error)
	shutDown func() error
	changed  func(ShutdownPlan)
	clock    func() time.Time

	mu      sync.Mutex
	stop    context.CancelFunc // set while the plan is on
	paused  int                // how many downloads were paused while another one was still going on
	calm    time.Time          // since when nothing happens
	at      time.Time          // when the PC shuts down, set during the warning
	problem string
}

func newShutdownPlanner(core *app.App, lifecycle *DesktopLifecycle) *shutdownPlanner {
	return &shutdownPlanner{
		activity: core.Manager().Activity,
		shutDown: power.ShutDown,
		clock:    time.Now,
		changed: func(plan ShutdownPlan) {
			if plan.SecondsLeft > 0 {
				lifecycle.ShowMainWindow() // it may be hidden, and only there can the user stop the shutdown
			}
			lifecycle.Emit(shutdownEvent)
		},
	}
}

// Plan returns what is planned at the moment.
func (p *shutdownPlanner) Plan() ShutdownPlan {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.planLocked()
}

func (p *shutdownPlanner) planLocked() ShutdownPlan {
	plan := ShutdownPlan{Enabled: p.stop != nil, Problem: p.problem}
	if plan.Enabled && !p.at.IsZero() {
		plan.SecondsLeft = max(1, int((p.at.Sub(p.clock())+time.Second-1)/time.Second))
	}
	return plan
}

// Set switches the plan on or off. It cannot be switched on when nothing is downloaded: the PC would shut down at once.
func (p *shutdownPlanner) Set(ctx context.Context, on bool) (ShutdownPlan, error) {
	var a job.Activity
	if on {
		var err error
		if a, err = p.activity(ctx); err != nil {
			return p.Plan(), err
		}
		if !a.Running && a.Queued == 0 {
			return p.Plan(), &job.AppError{Code: job.ErrInvalidRequest, Message: "Nothing is being downloaded at the moment."}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if on == (p.stop != nil) {
		return p.planLocked(), nil
	}
	p.paused, p.calm, p.at, p.problem = a.Paused, time.Time{}, time.Time{}, ""
	if !on {
		p.stop()
		p.stop = nil
		return p.planLocked(), nil
	}
	watch, stop := context.WithCancel(context.Background())
	p.stop = stop
	go p.watch(watch)
	return p.planLocked(), nil
}

// Now ends the warning at once. Without a warning it does nothing.
func (p *shutdownPlanner) Now() {
	p.mu.Lock()
	if p.stop != nil && !p.at.IsZero() {
		p.at = p.clock()
	}
	p.mu.Unlock()
}

func (p *shutdownPlanner) watch(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.look(ctx)
		}
	}
}

// look is called every second while the plan is on.
func (p *shutdownPlanner) look(ctx context.Context) {
	a, err := p.activity(ctx)
	busy := err != nil || a.Running || a.Queued > 0

	p.mu.Lock()
	if ctx.Err() != nil || p.stop == nil {
		p.mu.Unlock()
		return // switched off meanwhile
	}
	now, before, due := p.clock(), !p.at.IsZero(), false
	if busy && err == nil {
		p.paused = a.Paused
	}
	switch {
	case busy, a.Paused > p.paused: // the user has paused the last one, so it is not finished
		p.calm, p.at = time.Time{}, time.Time{}
	case p.calm.IsZero():
		p.calm = now
	case before:
		due = !now.Before(p.at)
	case now.Sub(p.calm) >= shutdownCalm:
		p.at = now.Add(shutdownWarning)
	}
	if due { // once only
		p.stop()
		p.stop, p.at = nil, time.Time{}
	}
	plan := p.planLocked()
	p.mu.Unlock()

	if due {
		log.Println("Desktop: all downloads are finished, the PC shuts down.")
		if err := p.shutDown(); err != nil {
			log.Printf("Desktop: the PC was not shut down: %v", err)
			p.mu.Lock()
			p.problem = "The PC could not be shut down: " + err.Error() + "."
			plan = p.planLocked()
			p.mu.Unlock()
		}
	}
	if due || before != (plan.SecondsLeft > 0) {
		p.changed(plan)
	}
}
