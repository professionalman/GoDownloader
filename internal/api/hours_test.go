package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"downloader/internal/hours"
	"downloader/internal/job"
	"downloader/internal/settings"
)

func TestSettingsAPI_DownloadHours(t *testing.T) {
	router, _, service := setupAPITestRouter(t)
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/api/v1/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	want := hours.Hours{Enabled: true, From: "01:00", To: "06:30", Days: []int{1, 2}}
	rec := put(`{"downloadHours":{"enabled":true,"from":"01:00","to":"06:30","days":[1,2]}}`)
	var st settings.AppSettings
	if err := json.NewDecoder(rec.Body).Decode(&st); err != nil || rec.Code != http.StatusOK || !reflect.DeepEqual(st.DownloadHours, want) {
		t.Fatalf("status %d, %+v, %v", rec.Code, st.DownloadHours, err)
	}
	// Wrong times change nothing, also not the other settings of the same request.
	rec = put(`{"queue":{"maxConcurrentDownloads":7},"downloadHours":{"enabled":true,"from":"01:00","to":"06:30","days":[]}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "choose at least one day") {
		t.Errorf("status %d: %s", rec.Code, rec.Body)
	}
	got, err := service.GetSettings(t.Context())
	if err != nil || !reflect.DeepEqual(got.DownloadHours, want) || got.Queue.MaxConcurrentDownloads == 7 {
		t.Errorf("stored %+v, %d at the same time, %v", got.DownloadHours, got.Queue.MaxConcurrentDownloads, err)
	}
}

// The next look at the download times would be up to 15 seconds later.
func TestSettingsAPI_DownloadHoursAreAppliedAtOnce(t *testing.T) {
	router, jobs, queue, manager, _ := setupRunNowAPIRouter(t, true)
	manager.SetScheduler(job.NewScheduler(jobs, queue, func(context.Context) int { return 1 }, manager.DispatchQueuedJob))
	ctx, cancel := context.WithCancel(t.Context())
	manager.StartBackgroundTasks(ctx)
	defer manager.Stop()
	defer cancel()
	now := time.Now()
	for _, on := range []bool{true, false} { // the second change comes certainly after the first look
		body := fmt.Sprintf(`{"downloadHours":{"enabled":%v,"from":%q,"to":%q,"days":[0,1,2,3,4,5,6]}}`,
			on, now.Add(5*time.Hour).Format("15:04"), now.Add(6*time.Hour).Format("15:04"))
		req := httptest.NewRequest("PUT", "/api/v1/settings", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		for end := time.Now().Add(8 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if a, err := manager.Activity(ctx); err == nil && a.Held == on {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("download times switched on: %v; not applied", on)
			}
		}
	}
}
