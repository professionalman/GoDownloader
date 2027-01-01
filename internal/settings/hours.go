package settings

import (
	"context"
	"encoding/json"
	"fmt"

	"downloader/internal/hours"
)

const (
	KeyDownloadHours = "download_hours"
	// KeyHoursIgnoredBy holds the IDs of the downloads that the user started although the download times did not allow it.
	KeyHoursIgnoredBy = "download_hours_ignored_by"
)

// DownloadHours returns the times at which downloads may run. They are read from the database only once, because every
// start of a download asks for them.
func (s *SettingsService) DownloadHours(ctx context.Context) hours.Hours {
	s.hoursMu.Lock()
	defer s.hoursMu.Unlock()
	if s.hours != nil {
		return *s.hours
	}
	raw, err := s.repo.Get(ctx, KeyDownloadHours)
	if err != nil {
		return hours.Default() // the next question reads again
	}
	h := hours.Default()
	if stored := (hours.Hours{}); raw != "" && json.Unmarshal([]byte(raw), &stored) == nil && stored.Validate() == nil {
		h = stored
	}
	s.hours = &h
	return h
}

// UpdateDownloadHours stores the times at which downloads may run.
func (s *SettingsService) UpdateDownloadHours(ctx context.Context, h hours.Hours) (*AppSettings, error) {
	if err := h.Validate(); err != nil {
		return nil, fmt.Errorf("download times: %w", err)
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	s.hoursMu.Lock()
	err = s.repo.Set(ctx, KeyDownloadHours, string(raw))
	if err == nil {
		s.hours = &h
	}
	s.hoursMu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("store the download times: %w", err)
	}
	return s.GetSettings(ctx)
}

// HoursIgnoredBy returns the downloads that the download times do not hold back.
func (s *SettingsService) HoursIgnoredBy(ctx context.Context) ([]string, error) {
	raw, err := s.repo.Get(ctx, KeyHoursIgnoredBy)
	if err != nil || raw == "" {
		return nil, err
	}
	var ids []string
	return ids, json.Unmarshal([]byte(raw), &ids)
}

// SetHoursIgnoredBy stores the downloads that the download times do not hold back.
func (s *SettingsService) SetHoursIgnoredBy(ctx context.Context, ids []string) error {
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return s.repo.Set(ctx, KeyHoursIgnoredBy, string(raw))
}
