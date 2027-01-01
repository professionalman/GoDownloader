package job

import (
	"context"
	"log"
	"net/url"
	"strings"
	"time"
)

// ILinkReplacer is implemented by engines that can continue a download with another link to the same file.
type ILinkReplacer interface {
	// LinkReplaced prepares a download that does not run. Before it continues, the engine makes sure that the new link leads
	// to the same file.
	LinkReplaced(ctx context.Context, jobID string) error
}

// ReplaceLink gives a paused or failed download another link to the same file, for example because the old one has expired,
// and lets it continue.
func (m *Manager) ReplaceLink(ctx context.Context, id, link string) (*Job, error) {
	// One after the other: of two links for the same download, each must see which server the one before has left.
	m.newLinks.Lock()
	defer m.newLinks.Unlock()
	j, err := m.getJobOrError(ctx, id)
	if err != nil {
		return nil, err
	}
	engine, _ := m.engines.Get(j.Engine)
	replacer, ok := engine.(ILinkReplacer)
	if j.Type != TypeDownload || !ok {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "Only a download with the built-in engine can get a new link."}
	}
	if !waitsForLink(j) {
		return nil, &AppError{Code: ErrInvalidJobState, Message: "Pause the download before you give it a new link."}
	}
	link = strings.TrimSpace(link)
	to, err := parseLink(link)
	if err != nil {
		return nil, err
	}
	if !isDirectHTTPEngine(m.engines.Detect(link)) {
		return nil, &AppError{Code: ErrInvalidURL, Message: "This link leads to a page, not to the file. Add it as a new download."}
	}
	from, err := url.Parse(j.Source)
	if err != nil {
		return nil, &AppError{Code: ErrInternalError, Message: "The old link of the download cannot be read."}
	}
	signIn := signInOf(to)
	if signIn != "" && (m.settings == nil || !m.settings.CanStoreSecrets()) {
		return nil, &AppError{Code: ErrSecretStorageUnavailable, Message: linkPasswordNotStorable}
	}

	if err := replacer.LinkReplaced(ctx, id); err != nil {
		log.Printf("ReplaceLink: job %s: %v", id, err)
		return nil, &AppError{Code: ErrInternalError, Message: "The new link could not be saved. Try again."}
	}
	// First the secrets of the old server are deleted, then the link is stored, then the new sign-in. So none of them can
	// reach the other server, whatever happens in between.
	j, err = m.mutateJob(ctx, id, userActionWait, func(j *Job) (bool, error) {
		if !waitsForLink(j) {
			return false, errJobChanged
		}
		if m.settings != nil {
			policy, err := m.settings.PolicyForNewLink(ctx, id, j.NetworkPolicy, from, to)
			if err != nil {
				return false, err
			}
			j.NetworkPolicy = policy
		}
		j.NetworkPolicy.HasSignIn = j.NetworkPolicy.HasSignIn || signIn != ""
		j.Source = withoutLinkCredentials(link)
		j.UpdatedAt = time.Now()
		return true, nil
	})
	if err != nil {
		return nil, asAppError(err, "the new link could not be saved")
	}
	if signIn != "" {
		if err := m.settings.SetJobSignIn(ctx, id, signIn); err != nil {
			log.Printf("ReplaceLink: job %s: %v", id, err)
			return nil, &AppError{Code: ErrInternalError, Message: "The password in the link could not be saved. Try again."}
		}
	}
	if j.Status == StatusPaused {
		return m.Resume(ctx, id)
	}
	return m.Retry(ctx, id)
}

func waitsForLink(j *Job) bool {
	return j.Status == StatusPaused || j.Status == StatusFailed
}
