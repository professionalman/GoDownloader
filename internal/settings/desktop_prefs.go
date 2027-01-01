package settings

import (
	"context"
	"strconv"
)

// KeyKeepAwake stores whether the PC stays awake while something is downloaded.
const KeyKeepAwake = "desktop_keep_awake"

// KeepAwake reports whether the PC stays awake while something is downloaded. It does unless the user switched it off.
func (s *SettingsService) KeepAwake(ctx context.Context) (bool, error) {
	val, err := s.repo.Get(ctx, KeyKeepAwake)
	return val != "false", err
}

// SetKeepAwake stores whether the PC stays awake while something is downloaded.
func (s *SettingsService) SetKeepAwake(ctx context.Context, enabled bool) error {
	return s.repo.Set(ctx, KeyKeepAwake, strconv.FormatBool(enabled))
}

// KeyNotifications stores whether notifications of Windows tell how downloads ended.
const KeyNotifications = "desktop_notifications"

// Notifications reports whether notifications of Windows tell how downloads ended. They do unless the user switched them off.
func (s *SettingsService) Notifications(ctx context.Context) (bool, error) {
	val, err := s.repo.Get(ctx, KeyNotifications)
	return val != "false", err
}

// SetNotifications stores whether notifications of Windows tell how downloads ended.
func (s *SettingsService) SetNotifications(ctx context.Context, enabled bool) error {
	return s.repo.Set(ctx, KeyNotifications, strconv.FormatBool(enabled))
}

// KeyTrayHintShown marks that the user was told once that closing the window keeps GoDownloader running.
const KeyTrayHintShown = "desktop_tray_hint_shown"

// TrayHintShown reports whether the hint was shown before.
func (s *SettingsService) TrayHintShown(ctx context.Context) (bool, error) {
	val, err := s.repo.Get(ctx, KeyTrayHintShown)
	return val == "true", err
}

// SetTrayHintShown records that the hint was shown.
func (s *SettingsService) SetTrayHintShown(ctx context.Context) error {
	return s.repo.Set(ctx, KeyTrayHintShown, "true")
}

// AdoptDefaultDownloadDirectory stores dir as the default download folder unless one is already stored.
func (s *SettingsService) AdoptDefaultDownloadDirectory(ctx context.Context, dir string) error {
	stored, err := s.repo.Get(ctx, KeyDefaultDownloadDirectory)
	if err != nil || stored != "" {
		return err
	}
	return s.repo.Set(ctx, KeyDefaultDownloadDirectory, dir)
}
