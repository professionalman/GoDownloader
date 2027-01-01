package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"downloader/internal/job"
)

// plannerTest is a planner whose downloads and clock the test controls. look is called by the test only.
type plannerTest struct {
	*shutdownPlanner
	activity  job.Activity
	busy      error // the database cannot be read
	now       time.Time
	shutdowns int
	refused   error
	told      []ShutdownPlan
}

func newPlannerTest(t *testing.T) *plannerTest {
	p := &plannerTest{now: time.Date(2027, 1, 2, 3, 0, 0, 0, time.UTC), activity: job.Activity{Running: true}}
	p.shutdownPlanner = &shutdownPlanner{
		activity: func(context.Context) (job.Activity, error) { return p.activity, p.busy },
		shutDown: func() error { p.shutdowns++; return p.refused },
		changed:  func(plan ShutdownPlan) { p.told = append(p.told, plan) },
		clock:    func() time.Time { return p.now },
	}
	if plan, err := p.Set(t.Context(), true); err != nil || plan != (ShutdownPlan{Enabled: true}) {
		t.Fatalf("switched on: %+v, %v", plan, err)
	}
	p.stop() // the test looks itself
	return p
}

func (p *plannerTest) pass(t *testing.T, seconds int) {
	for range seconds {
		p.now = p.now.Add(time.Second)
		p.look(t.Context())
	}
}

func TestShutdownAfterTheLastDownload(t *testing.T) {
	p := newPlannerTest(t)
	p.pass(t, 100)
	p.activity = job.Activity{Queued: 1} // between two downloads
	p.pass(t, 100)
	p.activity, p.busy = job.Activity{}, errors.New("busy")
	p.pass(t, 100)
	p.busy = nil
	p.pass(t, 5)
	if plan := p.Plan(); plan.SecondsLeft != 0 || len(p.told) != 0 {
		t.Fatalf("warned too early: %+v, %v", plan, p.told)
	}
	p.pass(t, 1)
	if plan := p.Plan(); plan.SecondsLeft != 60 || len(p.told) != 1 || p.told[0] != plan {
		t.Fatalf("the warning is %+v, the window was told %v", plan, p.told)
	}
	p.pass(t, 59)
	if plan := p.Plan(); plan.SecondsLeft != 1 || p.shutdowns != 0 {
		t.Fatalf("%+v, %d shutdowns", plan, p.shutdowns)
	}
	p.pass(t, 1)
	if p.shutdowns != 1 || p.Plan() != (ShutdownPlan{}) {
		t.Fatalf("%d shutdowns, then %+v", p.shutdowns, p.Plan())
	}
	p.pass(t, 300)
	if p.shutdowns != 1 {
		t.Errorf("%d shutdowns", p.shutdowns)
	}
}

func TestShutdownIsStopped(t *testing.T) {
	p := newPlannerTest(t)
	p.activity = job.Activity{}
	p.pass(t, 30)
	p.activity = job.Activity{Running: true} // a new download during the warning
	p.pass(t, 1)
	if plan := p.Plan(); plan != (ShutdownPlan{Enabled: true}) || len(p.told) != 2 {
		t.Fatalf("a new download does not end the warning: %+v, %v", plan, p.told)
	}
	p.activity = job.Activity{}
	p.pass(t, 30)
	if plan, err := p.Set(t.Context(), false); err != nil || plan != (ShutdownPlan{}) {
		t.Fatalf("switched off: %+v, %v", plan, err)
	}
	p.pass(t, 300)
	if p.shutdowns != 0 {
		t.Error("the PC was shut down although the user had stopped it")
	}
	if plan, err := p.Set(t.Context(), true); err == nil || plan.Enabled {
		t.Errorf("switched on while nothing is downloaded: %+v", plan)
	}
}

// Whoever pauses the last download wants to continue it. One that was paused before does not count.
func TestShutdownWaitsForAPausedDownload(t *testing.T) {
	p := newPlannerTest(t)
	p.activity = job.Activity{Running: true, Paused: 1}
	p.pass(t, 10)
	p.activity = job.Activity{Paused: 2}
	p.pass(t, 300)
	if plan := p.Plan(); plan != (ShutdownPlan{Enabled: true}) || len(p.told) != 0 {
		t.Fatalf("a paused download counts as finished: %+v, %v", plan, p.told)
	}
	p.activity = job.Activity{Running: true, Paused: 1}
	p.pass(t, 10)
	p.activity = job.Activity{Paused: 1}
	p.pass(t, 6)
	if plan := p.Plan(); plan.SecondsLeft != 60 {
		t.Fatalf("no warning after the last download: %+v", plan)
	}

	p = newPlannerTest(t)
	p.activity = job.Activity{Paused: 1}
	p.pass(t, 300)
	p.activity = job.Activity{} // the user has cancelled it
	p.pass(t, 6)
	if plan := p.Plan(); plan.SecondsLeft != 60 {
		t.Errorf("no warning after the paused download was cancelled: %+v", plan)
	}
}

// What is paused when the plan is switched on does not count either.
func TestShutdownIgnoresWhatWasPausedBefore(t *testing.T) {
	p := newPlannerTest(t)
	if _, err := p.Set(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	p.activity = job.Activity{Queued: 1, Paused: 3}
	if _, err := p.Set(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	p.stop()
	p.activity = job.Activity{Paused: 3}
	p.pass(t, 6)
	if plan := p.Plan(); plan.SecondsLeft != 60 {
		t.Errorf("no warning: %+v", plan)
	}
}

func TestShutdownNow(t *testing.T) {
	p := newPlannerTest(t)
	p.Now() // not before the warning
	p.pass(t, 1)
	p.activity = job.Activity{}
	p.pass(t, 10)
	p.refused = errors.New("another user is signed in on this PC")
	p.Now()
	p.pass(t, 1)
	want := ShutdownPlan{Problem: "The PC could not be shut down: another user is signed in on this PC."}
	if p.shutdowns != 1 || p.Plan() != want || p.told[len(p.told)-1] != want {
		t.Errorf("%d shutdowns, %+v, the window was told %v", p.shutdowns, p.Plan(), p.told)
	}
}

// The real watch ends with the plan.
func TestShutdownPlanRuns(t *testing.T) {
	told := make(chan ShutdownPlan, 1)
	p := &shutdownPlanner{
		activity: func(context.Context) (job.Activity, error) { return job.Activity{Running: true}, nil },
		shutDown: func() error { return nil },
		changed:  func(plan ShutdownPlan) { told <- plan },
		clock:    time.Now,
	}
	if _, err := p.Set(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.at = time.Now() // as if the warning were over, but something is downloaded again
	p.mu.Unlock()
	select {
	case plan := <-told:
		if plan != (ShutdownPlan{Enabled: true}) {
			t.Errorf("%+v", plan)
		}
	case <-time.After(10 * time.Second):
		t.Error("nobody looks at the downloads")
	}
	if _, err := p.Set(t.Context(), false); err != nil {
		t.Error(err)
	}
}
