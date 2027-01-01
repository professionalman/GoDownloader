package main

import (
	"fmt"
	"testing"
	"time"

	"downloader/internal/job"
)

func TestDesktopDownloadHours(t *testing.T) {
	svc, _, _ := newCovService(t, true)
	st, err := svc.UpdateSettings(`{"downloadHours":{"enabled":true,"from":"01:00","to":"06:30","days":[1,2]}}`)
	if err != nil || st.DownloadHours.String() != "01:00-06:30 from Mon Tue" {
		t.Fatalf("%+v, %v", st, err)
	}
	_, err = svc.UpdateSettings(`{"downloadHours":{"enabled":true,"from":"01:00","to":"25:00","days":[1,2]}}`)
	wantIPCCode(t, err, job.ErrInvalidRequest)
}

// The next look at the download times would be up to 15 seconds later.
func TestDesktopDownloadHoursAreAppliedAtOnce(t *testing.T) {
	svc, a, _ := newCovService(t, true)
	now := time.Now()
	for _, on := range []bool{true, false} { // the second change comes certainly after the first look
		if _, err := svc.UpdateSettings(fmt.Sprintf(`{"downloadHours":{"enabled":%v,"from":%q,"to":%q,"days":[0,1,2,3,4,5,6]}}`,
			on, now.Add(5*time.Hour).Format("15:04"), now.Add(6*time.Hour).Format("15:04"))); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(8 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if activity, err := a.Manager().Activity(t.Context()); err == nil && activity.Held == on {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("download times switched on: %v; not applied", on)
			}
		}
	}
}

func TestDesktopKeepAwake(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	svc.awake = newAwakeKeeper(a.Manager().Activity, func() bool { return true }, func(bool) error { return nil })
	if prefs, err := svc.GetDesktopPreferences(); err != nil || !prefs.KeepAwake {
		t.Fatalf("at first: %+v, %v", prefs, err)
	}
	if prefs, err := svc.SetKeepAwake(false); err != nil || prefs.KeepAwake || svc.awake.wanted.Load() {
		t.Errorf("switched off: %+v, %v", prefs, err)
	}
	if prefs, err := svc.SetKeepAwake(true); err != nil || !prefs.KeepAwake || !svc.awake.wanted.Load() {
		t.Errorf("switched on: %+v, %v", prefs, err)
	}
}

func TestDesktopNotifications(t *testing.T) {
	svc, _, _ := newCovService(t, false)
	svc.notifier = newNotifier(nil, nil, nil, nil, nil)
	if prefs, err := svc.GetDesktopPreferences(); err != nil || !prefs.Notifications {
		t.Fatalf("at first: %+v, %v", prefs, err)
	}
	for _, on := range []bool{true, false} {
		if prefs, err := svc.SetNotifications(on); err != nil || prefs.Notifications != on || svc.notifier.wanted.Load() != on {
			t.Errorf("switched on %v: %+v, %v", on, prefs, err)
		}
	}
}

func TestDesktopShutdownPlan(t *testing.T) {
	svc, a, _ := newCovService(t, false)
	_, err := svc.GetShutdownPlan()
	wantIPCCode(t, err, job.ErrInvalidRequest)

	svc.shutdown = newShutdownPlanner(a, NewDesktopLifecycle())
	svc.shutdown.shutDown = func() error { t.Error("the PC would have been shut down"); return nil }
	_, err = svc.SetShutdownPlan(true)
	wantIPCCode(t, err, job.ErrInvalidRequest) // nothing is downloaded

	seedCovJob(t, a, "waiting", job.StatusQueued, job.TypeDownload)
	if plan, err := svc.SetShutdownPlan(true); err != nil || !plan.Enabled {
		t.Fatalf("switched on: %+v, %v", plan, err)
	}
	svc.ShutDownNow() // not before everything is finished
	if plan, err := svc.GetShutdownPlan(); err != nil || *plan != (ShutdownPlan{Enabled: true}) {
		t.Errorf("%+v, %v", plan, err)
	}
	if plan, err := svc.SetShutdownPlan(false); err != nil || plan.Enabled {
		t.Errorf("switched off: %+v, %v", plan, err)
	}
}
