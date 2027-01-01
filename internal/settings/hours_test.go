package settings

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"downloader/internal/hours"
)

func TestDownloadHoursAreStored(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	if st, err := e.svc.GetSettings(ctx); err != nil || !reflect.DeepEqual(st.DownloadHours, hours.Default()) {
		t.Fatalf("at first: %+v, %v", st, err)
	}
	want := hours.Hours{Enabled: true, From: "22:30", To: "06:00", Days: []int{5, 6}}
	if st, err := e.svc.UpdateDownloadHours(ctx, want); err != nil || !reflect.DeepEqual(st.DownloadHours, want) {
		t.Fatalf("%+v, %v", st, err)
	}
	if _, err := e.svc.UpdateDownloadHours(ctx, hours.Hours{Enabled: true, From: "22:30", To: "06:00"}); err == nil {
		t.Error("times without a day were stored")
	}
	req := &UpdateSettingsRequest{DownloadHours: &hours.Hours{From: "late", To: "06:00", Days: []int{1}}}
	mustErrContain(t, e.svc.ValidateUpdate(ctx, req), `download times: "late" is not a time`)
	// After a restart.
	if got := NewSettingsService(e.repo, e.dir, e.dir).DownloadHours(ctx); !reflect.DeepEqual(got, want) {
		t.Errorf("stored as %+v", got)
	}
}

// Nothing waits because of times that cannot be read, but a database that is busy for a moment does not end them either.
func TestDownloadHoursThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	for name, stored := range map[string]string{"not JSON": "{", "no days": `{"enabled":true,"from":"23:00","to":"07:00"}`} {
		e := newCovEnv(t, false)
		if err := e.repo.Set(ctx, KeyDownloadHours, stored); err != nil {
			t.Fatal(err)
		}
		if got := e.svc.DownloadHours(ctx); got.Enabled {
			t.Errorf("%s: %+v", name, got)
		}
	}

	e := newCovEnv(t, false)
	if err := e.repo.Set(ctx, KeyDownloadHours, `{"enabled":true,"from":"23:00","to":"07:00","days":[1]}`); err != nil {
		t.Fatal(err)
	}
	e.repo.getErr = map[string]error{KeyDownloadHours: errors.New("busy")}
	e.svc.DownloadHours(ctx)
	e.repo.getErr = nil
	if !e.svc.DownloadHours(ctx).Enabled {
		t.Error("the times are forgotten after a busy database")
	}
	e.repo.getErr = map[string]error{KeyDownloadHours: errors.New("busy")}
	if !e.svc.DownloadHours(ctx).Enabled {
		t.Error("the times are asked from the database every time")
	}
}

func TestHoursIgnoredBy(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	if ids, err := e.svc.HoursIgnoredBy(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("at first: %v, %v", ids, err)
	}
	if err := e.svc.SetHoursIgnoredBy(ctx, []string{"job_1", "job_2"}); err != nil {
		t.Fatal(err)
	}
	if ids, err := e.svc.HoursIgnoredBy(ctx); err != nil || !slices.Equal(ids, []string{"job_1", "job_2"}) {
		t.Errorf("%v, %v", ids, err)
	}
}
