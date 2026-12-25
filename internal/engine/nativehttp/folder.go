package nativehttp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/sharelink"
)

const (
	folderTimeout  = 2 * time.Minute
	maxFolderPage  = 32 << 20
	folderAttempts = 3
)

var errDriveFolder = permanent("Google Drive did not show what is in this folder. It may not be shared with \"Anyone with the link\". Open the link in a private window of your browser to check that.", nil)

// ListFolder lists the files of a folder shared on Google Drive, through the same proxy as downloads.
func (e *Engine) ListFolder(ctx context.Context, runtime *networkpolicy.RuntimePolicy, source string) (*sharelink.Folder, error) {
	s, err := newRequestSettings(runtime)
	if err != nil {
		return nil, err
	}
	defer s.client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, folderTimeout)
	defer cancel()
	folder, err := sharelink.ReadFolder(ctx, source, func(ctx context.Context, address string) (string, error) {
		for attempt := 1; ; attempt++ {
			page, err := s.page(ctx, address)
			var failure *transferError
			if err == nil || attempt == folderAttempts || !errors.As(err, &failure) || !failure.Retryable {
				return page, err
			}
			select {
			case <-ctx.Done():
				return "", err
			case <-time.After(time.Duration(attempt) * folderRetryWait):
			}
		}
	})
	if errors.Is(err, sharelink.ErrFolderPage) {
		err = errDriveFolder
	}
	var failure *transferError
	if errors.As(err, &failure) {
		return nil, &job.AppError{Code: job.ErrEngineError, Message: failure.Msg}
	}
	return folder, err
}

// folderRetryWait is a variable for the tests.
var folderRetryWait = time.Second

// page loads a web page.
func (s *requestSettings) page(ctx context.Context, address string) (string, error) {
	resp, err := s.get(ctx, address, address, "", "")
	if err != nil {
		return "", networkError(err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", permanent("This folder was not found on Google Drive (404). It may have been deleted, or the link is not complete.", nil)
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", errDriveFolder
	default:
		return "", httpStatusError(resp.StatusCode, resp.Header)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFolderPage))
	if err != nil {
		return "", networkError(err)
	}
	return string(body), nil
}
