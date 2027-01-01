package main

import (
	"context"
	"log"
	"sync/atomic"
	"time"

	"downloader/internal/app"
	"downloader/internal/job"
	"downloader/internal/power"
)

// awakeInterval is how often the downloads are looked at. Windows waits at least a minute before it puts the PC to sleep.
const awakeInterval = 10 * time.Second

// awakeKeeper keeps the PC awake while something is downloaded, or waits for the download times. Only while the PC is
// plugged in: on battery, the power settings of Windows decide.
type awakeKeeper struct {
	wanted    atomic.Bool
	activity  func(context.Context) (job.Activity, error)
	pluggedIn func() bool
	set       func(awake bool) error
	now       chan struct{} // the setting has changed

	awake bool
}

func newAwakeKeeper(activity func(context.Context) (job.Activity, error), pluggedIn func() bool, set func(bool) error) *awakeKeeper {
	return &awakeKeeper{activity: activity, pluggedIn: pluggedIn, set: set, now: make(chan struct{}, 1)}
}

// keepAwakeForDownloads keeps the PC awake for the downloads of core until the program ends.
func keepAwakeForDownloads(core *app.App) *awakeKeeper {
	k := newAwakeKeeper(core.Manager().Activity, power.PluggedIn, power.NewAwake("GoDownloader is downloading.").Set)
	wanted, err := core.Settings().KeepAwake(context.Background())
	k.Want(wanted || err != nil)
	go k.Run(context.Background())
	return k
}

// Want says whether the user wants the PC to stay awake.
func (k *awakeKeeper) Want(wanted bool) {
	k.wanted.Store(wanted)
	select {
	case k.now <- struct{}{}:
	default:
	}
}

// Run keeps the PC awake until ctx ends.
func (k *awakeKeeper) Run(ctx context.Context) {
	ticker := time.NewTicker(awakeInterval)
	defer ticker.Stop()
	for {
		k.update(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-k.now:
		}
	}
}

func (k *awakeKeeper) update(ctx context.Context) {
	awake := k.wanted.Load() && k.busy(ctx) && k.pluggedIn()
	if awake == k.awake {
		return
	}
	if err := k.set(awake); err != nil {
		log.Printf("Desktop: whether the PC stays awake could not be changed: %v", err)
		return
	}
	k.awake = awake
	log.Printf("Desktop: the PC stays awake for downloads: %v", awake)
}

func (k *awakeKeeper) busy(ctx context.Context) bool {
	a, err := k.activity(ctx)
	if err != nil {
		return k.awake // the database is busy; the next look decides
	}
	return a.Running || a.Held && a.Queued > 0
}
