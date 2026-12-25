package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"downloader/internal/browserhost"
	"downloader/internal/buildinfo"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// runBrowserHost answers one message of the browser extension (see internal/browserhost). The browser started this
// process; standard output belongs to the answer.
func runBrowserHost(args []string) int {
	log.SetOutput(io.Discard) // the browser may keep what is written to standard error
	dataRoot, err := desktopDataRootPath()
	if err != nil {
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), browserhost.HostTimeout)
	defer cancel()
	host := browserhost.Host{
		DataRoot: dataRoot,
		Version:  buildinfo.Current().Version,
		Updating: func() bool { return updateIsBeingInstalled(dataRoot) },
		Start:    startInBackground,
	}
	if err := host.Run(ctx, args, os.Stdin, os.Stdout); err != nil {
		return 1
	}
	return 0
}

// updateIsBeingInstalled reports whether the update helper is at work: its plan exists that long. A plan that is older
// was left behind by an interrupted update.
func updateIsBeingInstalled(dataRoot string) bool {
	info, err := os.Stat(filepath.Join(dataRoot, "updates", "plan.json"))
	return err == nil && time.Since(info.ModTime()).Abs() < 15*time.Minute
}

// answerBrowser carries out a request of the browser extension in the running GoDownloader.
func (s *DesktopService) answerBrowser(req browserhost.Request) browserhost.Response {
	done := browserhost.Response{OK: true, App: buildinfo.Current().Version, Running: true}
	if req.Type != browserhost.TypeAdd {
		return done
	}
	engine := s.app.Manager().GetEngineRegistry().Detect(req.URL)
	if req.Kind == browserhost.KindPage && engine != "ytdlp" {
		// As a plain link, the page itself would be saved.
		return browserhost.Response{Error: "GoDownloader does not know this website as a video site. Right-click the video or its link instead."}
	}
	j, err := s.addFromBrowser(req, engine)
	if err != nil {
		var appErr *job.AppError
		if errors.As(err, &appErr) {
			return browserhost.Response{Error: appErr.Message}
		}
		log.Printf("browser: the download was not added: %v", err)
		return browserhost.Response{Error: "GoDownloader could not add this download. Open GoDownloader and add the link there."}
	}
	// Videos and torrents ask what to download; a plain file must not interrupt the user.
	if j.Type != job.TypeDownload {
		s.mu.Lock()
		lifecycle := s.lifecycle
		s.mu.Unlock()
		if lifecycle != nil {
			go lifecycle.ShowMainWindow()
		}
	}
	return done
}

// addFromBrowser creates a download like a link entered in the window with all options left as they are.
func (s *DesktopService) addFromBrowser(req browserhost.Request, engine string) (*job.Job, error) {
	ctx, manager := context.Background(), s.app.Manager()
	// Only the built-in engine keeps a header away from other servers after a redirect.
	if referrer := referrerFor(req.Referrer, req.URL); referrer != "" && engine == string(job.EngineFamilyNativeHTTP) {
		if st, err := s.app.Settings().GetSettings(ctx); err == nil && !hasReferer(st.Network.HTTPHeaders) {
			headers := append(slices.Clone(st.Network.HTTPHeaders), networkpolicy.HTTPHeader{Name: "Referer", Value: referrer, Sensitive: true})
			j, err := manager.CreateWithOptions(ctx, req.URL, job.CreateOptions{NetworkPolicy: &networkpolicy.JobNetworkPolicyOverride{HTTPHeaders: &headers}})
			if err == nil {
				return j, nil
			}
			// The header may be what failed, for example without secure storage. Most downloads work without it.
		}
	}
	return manager.CreateWithOptions(ctx, req.URL, job.CreateOptions{})
}

func hasReferer(headers []networkpolicy.HTTPHeader) bool {
	return slices.ContainsFunc(headers, func(h networkpolicy.HTTPHeader) bool { return strings.EqualFold(h.Name, "Referer") })
}

// referrerFor returns what a browser tells the server of target about the page: the whole address on the same server,
// otherwise only the name of the site, and nothing when the page was encrypted and the target is not
// ("strict-origin-when-cross-origin", the default of browsers).
func referrerFor(page, target string) string {
	from, err := url.Parse(page)
	if err != nil || from.Host == "" {
		return ""
	}
	to, err := url.Parse(target)
	if err != nil || (from.Scheme == "https" && to.Scheme != "https") {
		return ""
	}
	if to.User != nil {
		return "" // with own headers, a sign-in header from the settings would replace the password of the link
	}
	if from.Scheme == to.Scheme && strings.EqualFold(from.Host, to.Host) {
		return page
	}
	return from.Scheme + "://" + from.Host + "/"
}

// =========================================================================
// BROWSER SETTINGS
// =========================================================================

// BrowserConnection is a browser in the settings.
type BrowserConnection struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Connected bool   `json:"connected"`
}

// BrowserSettings is what Settings > Browser shows.
type BrowserSettings struct {
	Browsers        []BrowserConnection `json:"browsers"`
	ExtensionFolder string              `json:"extensionFolder"`
}

func (s *DesktopService) browserIntegration() (*browserhost.Integration, error) {
	if s.browsers == nil {
		return nil, makeIPCError("BROWSER_UNAVAILABLE", "Browsers cannot be connected here.")
	}
	return s.browsers, nil
}

// GetBrowserSettings returns which browsers are connected.
func (s *DesktopService) GetBrowserSettings() (*BrowserSettings, error) {
	browsers, err := s.browserIntegration()
	if err != nil {
		return nil, err
	}
	connected, err := browsers.Connected()
	if err != nil {
		log.Printf("browser: the connections cannot be read: %v", err)
		return nil, makeIPCError("BROWSER_STATE_FAILED", "Windows did not say which browsers are connected.")
	}
	result := &BrowserSettings{ExtensionFolder: browsers.ExtensionFolder()}
	for _, b := range browserhost.Browsers {
		result.Browsers = append(result.Browsers, BrowserConnection{ID: b.ID, Name: b.Name, Connected: connected[b.ID]})
	}
	return result, nil
}

// SetBrowserConnected connects a browser with GoDownloader, or ends that.
func (s *DesktopService) SetBrowserConnected(id string, connected bool) (*BrowserSettings, error) {
	browsers, err := s.browserIntegration()
	if err != nil {
		return nil, err
	}
	if err := browsers.Set(id, connected); err != nil {
		log.Printf("browser: %s was not changed: %v", id, err)
		return nil, makeIPCError("BROWSER_CHANGE_FAILED", "The connection could not be changed. Check that the drive with your Windows profile is not full, then try again.")
	}
	return s.GetBrowserSettings()
}

// OpenExtensionFolder shows the folder of the extension in Explorer, selected, so that it can be dragged into the
// browser.
func (s *DesktopService) OpenExtensionFolder() error {
	browsers, err := s.browserIntegration()
	if err != nil {
		return err
	}
	folder := browsers.ExtensionFolder()
	if _, err := os.Stat(folder); err != nil {
		return makeIPCError("FILE_NOT_FOUND", "The folder is not there yet. Switch on a browser first.")
	}
	if err := showInExplorer(folder, true); err != nil {
		return makeIPCError(job.ErrInternalError, "Windows Explorer could not be started.")
	}
	return nil
}
