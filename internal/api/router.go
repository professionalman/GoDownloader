package api

import (
	"net/http"
	"os/exec"
	"runtime"

	"github.com/gorilla/mux"
	"github.com/rs/cors"

	"downloader/internal/config"
	"downloader/internal/events"
	"downloader/internal/job"
	"downloader/internal/mediaauth"
	"downloader/internal/settings"
	"downloader/internal/storage"
	"downloader/internal/tracker"
)

// NewRouter sets up the HTTP router with API routes, SSE, and static file serving.
func NewRouter(cfg *config.Config, manager *job.Manager, sseHandler *events.SSEHandler, settingsService *settings.SettingsService, dependencies ...any) http.Handler {
	r := mux.NewRouter()
	h := NewHandler(manager, settingsService)
	var secManager *SecurityManager
	for _, dependency := range dependencies {
		switch value := dependency.(type) {
		case *SecurityManager:
			secManager = value
		case storage.ICategoryRepository:
			h.SetCategoryRepository(value)
		case *tracker.Service:
			h.SetTrackerService(value)
		case *mediaauth.Service:
			h.SetMediaAuthService(value)
		case ManagedToolService:
			h.SetManagedToolService(value)
		}
	}
	if secManager == nil {
		secManager = NewSecurityManager(cfg)
	}

	// Global root middleware: Host header validation (blocks DNS rebinding attacks)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !secManager.ValidateHost(req) {
				writeError(w, http.StatusForbidden, "FORBIDDEN", "invalid host header")
				return
			}
			next.ServeHTTP(w, req)
		})
	})

	// API routes
	api := r.PathPrefix("/api/v1").Subrouter()
	api.Use(secManager.SecurityMiddleware)

	// Session bootstrap endpoint
	api.HandleFunc("/auth/session", secManager.SessionBootstrapHandler).Methods("GET")

	api.HandleFunc("/sync/snapshot", h.GetSyncSnapshot).Methods("GET")
	api.HandleFunc("/jobs/batch", h.CreateBatchJobs).Methods("POST")
	api.HandleFunc("/jobs/bulk", h.BulkAction).Methods("POST")
	api.HandleFunc("/jobs/recovery-summary", h.GetRecoverySummary).Methods("GET")
	api.HandleFunc("/jobs", h.CreateJob).Methods("POST")
	api.HandleFunc("/jobs", h.GetJobs).Methods("GET")
	api.HandleFunc("/jobs/torrent", h.CreateTorrentJob).Methods("POST")
	api.HandleFunc("/jobs/{id}/torrent/files", h.GetTorrentFiles).Methods("GET")
	api.HandleFunc("/jobs/{id}/torrent/start", h.StartTorrent).Methods("POST")
	api.HandleFunc("/jobs/{id}/torrent/trackers", h.AddTorrentTrackers).Methods("POST")
	api.HandleFunc("/jobs/{id}/torrent/seeding-policy", h.UpdateSeedingPolicy).Methods("PUT")
	api.HandleFunc("/jobs/{id}/stop-seeding", h.StopSeeding).Methods("POST")
	api.HandleFunc("/jobs/{id}/network", h.UpdateJobNetwork).Methods("PUT")
	api.HandleFunc("/jobs/{id}/capabilities", h.GetJobCapabilities).Methods("GET")
	api.HandleFunc("/jobs/{id}/priority", h.SetJobPriority).Methods("PUT")
	api.HandleFunc("/jobs/{id}/link", h.ReplaceJobLink).Methods("PUT")
	api.HandleFunc("/jobs/{id}/checksum", h.CompareJobChecksum).Methods("POST")
	api.HandleFunc("/jobs/{id}", h.GetJob).Methods("GET")
	api.HandleFunc("/jobs/{id}/pause", h.PauseJob).Methods("POST")
	api.HandleFunc("/jobs/{id}/resume", h.ResumeJob).Methods("POST")
	api.HandleFunc("/jobs/{id}/retry", h.RetryJob).Methods("POST")
	api.HandleFunc("/jobs/{id}/run-now", h.RunNowJob).Methods("POST")
	api.HandleFunc("/jobs/{id}/cancel", h.CancelJob).Methods("POST")
	api.HandleFunc("/jobs/{id}", h.DeleteJob).Methods("DELETE")
	api.HandleFunc("/jobs/{id}/format", h.SelectFormat).Methods("POST")

	api.HandleFunc("/categories", h.GetCategories).Methods("GET")
	api.HandleFunc("/categories", h.CreateCategory).Methods("POST")
	api.HandleFunc("/categories/{id}", h.UpdateCategory).Methods("PUT")
	api.HandleFunc("/categories/{id}", h.DeleteCategory).Methods("DELETE")

	api.HandleFunc("/media-auth", h.GetMediaAuth).Methods("GET")
	api.HandleFunc("/media-auth", h.UpdateMediaAuth).Methods("PUT")
	api.HandleFunc("/media-auth/cookies", h.ImportMediaCookies).Methods("POST")
	api.HandleFunc("/media-auth/cookies", h.DeleteMediaCookies).Methods("DELETE")

	// Managed yt-dlp (authenticated acquisition). Same session/origin protection as every /api/v1 route.
	api.HandleFunc("/tools/yt-dlp", h.GetYtdlpTool).Methods("GET")
	api.HandleFunc("/tools/media-dependencies", h.GetMediaDependencies).Methods("GET")
	// Mutations require the authentication system (refused under DISABLE_AUTH) plus an allowed origin.
	api.Handle("/tools/yt-dlp/install", secManager.RequireAuthenticatedSensitiveAction(http.HandlerFunc(h.InstallYtdlpTool))).Methods("POST")
	api.Handle("/tools/yt-dlp/update", secManager.RequireAuthenticatedSensitiveAction(http.HandlerFunc(h.UpdateYtdlpTool))).Methods("POST")
	api.Handle("/tools/yt-dlp/check-update", secManager.RequireAuthenticatedSensitiveAction(http.HandlerFunc(h.CheckYtdlpToolUpdate))).Methods("POST")
	api.Handle("/tools/components/{name}/install", secManager.RequireAuthenticatedSensitiveAction(http.HandlerFunc(h.InstallComponentTool))).Methods("POST")

	api.HandleFunc("/queue", h.GetQueueSnapshot).Methods("GET")
	api.HandleFunc("/queue/reorder", h.ReorderQueue).Methods("PUT")
	api.HandleFunc("/settings", h.GetSettings).Methods("GET")
	api.HandleFunc("/settings", h.UpdateSettings).Methods("PUT")
	api.HandleFunc("/capabilities", h.GetCapabilities).Methods("GET")
	api.HandleFunc("/capabilities/resolve", h.ResolveCapabilities).Methods("POST")
	api.HandleFunc("/folders/list", h.ListSharedFolder).Methods("POST")
	api.HandleFunc("/tracker-sources", h.GetTrackerSources).Methods("GET")
	api.HandleFunc("/tracker-sources", h.CreateTrackerSource).Methods("POST")
	api.HandleFunc("/tracker-sources/refresh", h.RefreshAllTrackerSources).Methods("POST")
	api.HandleFunc("/tracker-sources/{id}", h.UpdateTrackerSource).Methods("PUT")
	api.HandleFunc("/tracker-sources/{id}", h.DeleteTrackerSource).Methods("DELETE")
	api.HandleFunc("/tracker-sources/{id}/refresh", h.RefreshTrackerSource).Methods("POST")

	api.Handle("/events", sseHandler).Methods("GET")

	// Config endpoint
	api.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"downloadDir": cfg.DownloadDir,
		})
	}).Methods("GET")

	// Open downloads folder
	api.HandleFunc("/open-folder", func(w http.ResponseWriter, r *http.Request) {
		openFolder(cfg.DownloadDir)
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}).Methods("POST")

	// Serve static frontend files
	spa := spaHandler{staticPath: cfg.WebDir, indexPath: "index.html"}
	r.PathPrefix("/").Handler(spa)

	// CORS - local loopback & local dev origins only
	c := cors.New(cors.Options{
		AllowOriginFunc:  secManager.isAllowedOriginString,
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Content-Type", "X-CSRF-Token", "Last-Event-ID"},
		AllowCredentials: true,
	})

	return c.Handler(r)
}

// spaHandler serves the React SPA static files.
type spaHandler struct {
	staticPath string
	indexPath  string
}

func (h spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	http.FileServer(http.Dir(h.staticPath)).ServeHTTP(w, r)
}

// openFolder opens the given directory in the system file explorer.
func openFolder(dir string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	cmd.Start()
}
