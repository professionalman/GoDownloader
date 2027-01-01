package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"downloader/internal/job"
)

func TestAwakeKeeper(t *testing.T) {
	var (
		activity  job.Activity
		problem   error
		pluggedIn = true
		calls     []bool
	)
	k := newAwakeKeeper(
		func(context.Context) (job.Activity, error) { return activity, problem },
		func() bool { return pluggedIn },
		func(awake bool) error { calls = append(calls, awake); return nil })
	k.Want(true)
	for _, step := range []struct {
		name   string
		change func()
		want   []bool // what Windows is told in this step
	}{
		{"nothing to do", func() {}, nil},
		{"a download waits for a free place", func() { activity = job.Activity{Queued: 1} }, nil},
		{"it runs", func() { activity = job.Activity{Running: true} }, []bool{true}},
		{"it still runs", func() {}, nil},
		{"the database is busy", func() { activity, problem = job.Activity{}, errors.New("busy") }, nil},
		{"on battery", func() { activity, problem, pluggedIn = job.Activity{Running: true}, nil, false }, []bool{false}},
		{"plugged in again", func() { pluggedIn = true }, []bool{true}},
		{"finished", func() { activity = job.Activity{} }, []bool{false}},
		{"waits for the night", func() { activity = job.Activity{Queued: 1, Held: true} }, []bool{true}},
		{"nothing waits", func() { activity = job.Activity{Held: true} }, []bool{false}},
		{"switched off", func() { activity = job.Activity{Running: true}; k.Want(false) }, nil},
		{"switched on", func() { k.Want(true) }, []bool{true}},
	} {
		calls = nil
		step.change()
		k.update(t.Context())
		if !slices.Equal(calls, step.want) {
			t.Errorf("%s: told Windows %v, want %v", step.name, calls, step.want)
		}
	}
}

// When Windows refuses, the next look tries again.
func TestAwakeKeeperTriesAgain(t *testing.T) {
	tries := 0
	k := newAwakeKeeper(
		func(context.Context) (job.Activity, error) { return job.Activity{Running: true}, nil },
		func() bool { return true },
		func(bool) error { tries++; return errors.New("refused") })
	k.Want(true)
	k.update(t.Context())
	k.update(t.Context())
	if tries != 2 || k.awake {
		t.Errorf("tries %d, awake %v", tries, k.awake)
	}
}
