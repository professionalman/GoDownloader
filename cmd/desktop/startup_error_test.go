package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"downloader/internal/app"
	"downloader/internal/applog"
	"downloader/internal/database"
	"downloader/internal/securestore"

	"github.com/mattn/go-sqlite3"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// Real failures of a start, as the core reports them.
func TestStartErrorText_RealFailures(t *testing.T) {
	const dataRoot = `C:\Data\GoDownloader`
	start := func(t *testing.T, prepare func(root, dbPath string)) string {
		t.Helper()
		root := t.TempDir()
		dbPath := filepath.Join(root, "downloader.db")
		prepare(root, dbPath)
		core, err := startCore(coreTestConfig(t, root), dbPath, func(string, string) bool {
			t.Error("asked about saved passwords")
			return false
		})
		if err == nil {
			_ = core.Shutdown(5 * time.Second)
			t.Fatal("the start did not fail")
		}
		return startErrorText(err, dataRoot)
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("not a database", func(t *testing.T) {
		got := start(t, func(_, dbPath string) { write(t, dbPath, strings.Repeat("this is not a database ", 200)) })
		if got != "The data of GoDownloader is damaged." {
			t.Fatal(got)
		}
	})
	t.Run("in use", func(t *testing.T) {
		got := start(t, func(root, dbPath string) { startCoreForTest(t, root) })
		if got != "The data of GoDownloader is in use by another program." {
			t.Fatal(got)
		}
	})
	t.Run("data folder blocked", func(t *testing.T) {
		got := start(t, func(root, _ string) { write(t, filepath.Join(root, "data"), "x") })
		if got != "GoDownloader cannot write to its data folder "+dataRoot+"." {
			t.Fatal(got)
		}
	})
	t.Run("newer version", func(t *testing.T) {
		got := start(t, func(_, dbPath string) {
			db, err := database.New(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Conn().Exec("PRAGMA user_version = 99"); err != nil {
				t.Fatal(err)
			}
			_ = db.Close()
		})
		if !strings.Contains(got, "newer version of GoDownloader") {
			t.Fatal(got)
		}
	})
}

func TestStartErrorText_Classes(t *testing.T) {
	const full, folder, unexpected = "The drive is full.", `GoDownloader cannot write to its data folder D:\x.`, "An unexpected error occurred."
	cases := []struct {
		err  error
		want string
	}{
		{sqlite3.Error{Code: sqlite3.ErrFull}, full},
		{syscall.ENOSPC, full},
		{sqlite3.Error{Code: sqlite3.ErrReadonly}, folder},
		{&fs.PathError{Op: "mkdir", Path: `D:\x`, Err: fs.ErrPermission}, folder},
		{sqlite3.Error{Code: sqlite3.ErrBusy}, "The data of GoDownloader is in use by another program."},
		{sqlite3.Error{Code: sqlite3.ErrConstraint}, unexpected},
		{fmt.Errorf("%w: %w", app.ErrMasterKey, fs.ErrPermission), unexpected},
		{fmt.Errorf("%w: %w", app.ErrMasterKey, securestore.ErrProviderUnavailable), unexpected},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			err  error
			want string
		}{&fs.PathError{Op: "write", Path: `D:\x`, Err: syscall.Errno(112)}, full})
	}
	for _, tc := range cases {
		if got := startErrorText(fmt.Errorf("start: %w", tc.err), `D:\x`); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestReportStartFailure_NamesTheLog(t *testing.T) {
	appData := t.TempDir()
	restoreStdLog(t) // after TempDir: the log files are closed before the folder is removed
	t.Setenv("APPDATA", appData)
	t.Setenv(applog.DisableEnv, "")
	var title, text string
	show := func(a, b string) { title, text = a, b }

	if code := reportStartFailure(errors.New("secret detail"), show); code != 1 {
		t.Fatalf("exit code %d", code)
	}
	logFile := filepath.Join(appData, "GoDownloader", "logs", "godownloader.log")
	if title != "GoDownloader could not start" || text != "An unexpected error occurred.\n\nDetails: "+logFile {
		t.Fatalf("message %q %q", title, text)
	}
	if data, err := os.ReadFile(logFile); err != nil || !strings.Contains(string(data), "secret detail") {
		t.Fatalf("the log does not contain the error: %v", err)
	}

	title = ""
	if code := reportStartFailure(errStartDeclined, show); code != 1 || title != "" {
		t.Fatalf("a message after the user's own No: %d %q", code, title)
	}
}

// The key of the saved passwords is missing in the Windows Credential Manager. It is never stored there, instead of
// stored and deleted: a deleted key stays readable for a moment while other programs change their own.
func TestStartCore_LostPasswordKey(t *testing.T) {
	t.Setenv(securestore.DefaultLegacyEnvVar, "")
	t.Setenv("GODOWNLOADER_MASTER_KEY", "")
	root := t.TempDir()
	dbPath := filepath.Join(root, "downloader.db")
	ctx := context.Background()
	target := fmt.Sprintf("GoDownloader/Test/lost-key-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Setenv("GODOWNLOADER_KEY_TARGET", target)
	t.Cleanup(func() { _ = securestore.NewDefaultKeyProvider().DeleteKey(target) })
	savedPasswords := func(change func(repo *database.SQLiteSecretRepository)) int {
		t.Helper()
		db, err := database.New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		repo := database.NewSQLiteSecretRepository(db)
		if change != nil {
			change(repo)
		}
		n, err := repo.CountSecrets(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	savedPasswords(func(repo *database.SQLiteSecretRepository) {
		cipher, err := securestore.NewCipher(bytes.Repeat([]byte{1}, 32))
		if err != nil {
			t.Fatal(err)
		}
		if err := securestore.NewStore(repo, cipher).Put(ctx, "settings", "global", "qbittorrent_password", "hunter2"); err != nil {
			t.Fatal(err)
		}
	})
	backup := dbPath + ".before-secret-reset.bak"

	asked := 0
	_, err := startCore(coreTestConfig(t, root), dbPath, func(_, question string) bool { asked++; return false })
	if !errors.Is(err, errStartDeclined) || asked != 1 {
		t.Fatalf("after No: %v, asked %d times", err, asked)
	}
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) || savedPasswords(nil) != 1 {
		t.Fatalf("something was changed after No: %v", err)
	}

	core, err := startCore(coreTestConfig(t, root), dbPath, func(string, string) bool { return true })
	if err != nil {
		t.Fatalf("after Yes: %v", err)
	}
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if savedPasswords(nil) != 0 {
		t.Fatal("the password is still stored")
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("no backup: %v", err)
	}
}

// fatalError contains a fatal error of Wails. That one cannot be printed: it has no cause, which only Wails can set, and the
// nil pointer fault ends the whole test program on some servers (golang/go#81238).
type fatalError struct{}

func (fatalError) Error() string { return "fatal" }
func (fatalError) Unwrap() error { return &application.FatalError{} }

func TestWailsErrors(t *testing.T) {
	restoreStdLog(t)
	t.Setenv(applog.DisableEnv, "off")
	var mu sync.Mutex
	var steps []string
	add := func(s string) { mu.Lock(); defer mu.Unlock(); steps = append(steps, s) }
	newErrors := func() *wailsErrors {
		steps = nil
		quitting := false
		return newWailsErrors(
			func() bool { return quitting },
			func(context.Context) error { quitting = true; add("stop"); return nil }, // as DesktopLifecycle.saveAndStop
			func(title, _ string) { add(title) })
	}

	w := newErrors()
	w.handleError(errors.New("the tray icon could not be added"))
	if len(steps) != 0 {
		t.Fatalf("a harmless error: %q", steps)
	}

	// Two fatal errors at the same time: the downloads are saved, and the user sees one message.
	fatal := fmt.Errorf("wrapped: %w", fatalError{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { w.fail(fatal) })
	}
	wg.Wait()
	if !reflect.DeepEqual(steps, []string{"stop", startErrorTitle}) {
		t.Fatalf("steps = %q", steps)
	}

	w = newErrors()
	w.started.Store(true)
	exitCode := 0
	w.handlePanic(&application.PanicDetails{Error: errors.New("boom"), FullStackTrace: "main.callback"}, func(code int) { exitCode = code })
	if !reflect.DeepEqual(steps, []string{"stop", "GoDownloader has to close"}) || exitCode != 1 {
		t.Fatalf("steps = %q, exit code %d", steps, exitCode)
	}

	// A quiet start says nothing about an error until the window has shown its page.
	w = newErrors()
	w.quiet = true
	w.fail(fatal)
	w.tell("the end of a failed start", "")
	if !reflect.DeepEqual(steps, []string{"stop"}) {
		t.Fatalf("quiet start: steps = %q", steps)
	}
	w = newErrors()
	w.quiet = true
	w.started.Store(true)
	w.fail(fatal)
	if !reflect.DeepEqual(steps, []string{"stop", "GoDownloader has to close"}) {
		t.Fatalf("after a quiet start: steps = %q", steps)
	}

	// The user already quit: a message would keep the process open while an update waits for its end.
	w = newErrors()
	w.started.Store(true)
	w.quitting = func() bool { return true }
	w.fail(fatal)
	if !reflect.DeepEqual(steps, []string{"stop"}) {
		t.Fatalf("while quitting: steps = %q", steps)
	}
}

// Wails gives no type to the errors of the WebView2 window that end the process; they are recognised by the function
// that reports them. This fails when a new Wails version renames it.
func TestEndsProcess_WebViewErrors(t *testing.T) {
	if !errorCallbackForTest() || calledFrom("edge.(*Chromium).somethingElse") {
		t.Fatal("callers are not recognised")
	}
	file, _ := runtime.FuncForPC(reflect.ValueOf(application.New).Pointer()).FileLine(0)
	source, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "internal", "webview2", "pkg", "edge", "chromium.go"))
	if err != nil {
		t.Skipf("Wails source not available: %v", err)
	}
	text := strings.ReplaceAll(string(source), "\r\n", "\n")
	if !strings.HasSuffix(webViewFatalFunc, ".errorCallback") ||
		!strings.Contains(text, "func (e *Chromium) errorCallback(err error) {\n\te.globalErrorCallback(err)\n\tos.Exit(1)\n}") {
		t.Fatal("Wails reports fatal WebView2 errors in another way now; adapt endsProcess")
	}
}

func errorCallbackForTest() bool {
	return calledFrom("main.errorCallbackForTest") || calledFrom("desktop.errorCallbackForTest")
}
