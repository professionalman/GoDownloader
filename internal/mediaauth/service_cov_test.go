package mediaauth

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/securestore"
)

func covCipher(t *testing.T) *securestore.Cipher {
	t.Helper()
	c, err := securestore.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type putFailSecretRepo struct {
	fakeSecretRepo
	setErr error
}

func (r *putFailSecretRepo) SetSecret(context.Context, string, string, string, []byte) error {
	return r.setErr
}

func TestNewServiceDefaultsCov(t *testing.T) {
	s := NewService(nil, nil, "")
	want, _ := filepath.Abs(filepath.Join(".", "data", "tmp", "auth"))
	if s.TempAuthDir() != want {
		t.Fatalf("TempAuthDir = %q, want %q", s.TempAuthDir(), want)
	}
	dir := t.TempDir()
	if got := NewService(nil, nil, dir).TempAuthDir(); got != dir {
		t.Fatalf("TempAuthDir = %q", got)
	}
}

func TestGetSettingsCov(t *testing.T) {
	ctx := context.Background()
	t.Run("no repo no store", func(t *testing.T) {
		got, err := NewService(nil, nil, t.TempDir()).GetSettings(ctx)
		if err != nil || got.Mode != ModeNone || got.HasCookieFile {
			t.Fatalf("got %+v err %v", got, err)
		}
	})
	t.Run("store without repository is treated as no cookie", func(t *testing.T) {
		got, err := NewService(nil, securestore.NewStore(nil, nil), t.TempDir()).GetSettings(ctx)
		if err != nil || got.HasCookieFile {
			t.Fatalf("got %+v err %v", got, err)
		}
	})
	t.Run("repo get error", func(t *testing.T) {
		repo := &errorSettingsRepo{fakeSettingsRepo: *newFakeSettingsRepo(), getErr: errors.New("db gone")}
		_, err := NewService(repo, nil, t.TempDir()).GetSettings(ctx)
		if err == nil || !strings.Contains(err.Error(), "db gone") {
			t.Fatalf("err %v", err)
		}
	})
	for _, tc := range []struct{ name, raw string }{
		{"invalid json", "{not json"},
		{"cookie mode without cookie", `{"mode":"cookie_file"}`},
		{"unknown mode", `{"mode":"magic"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeSettingsRepo()
			repo.settings[SettingKeyMediaAuth] = tc.raw
			got, err := NewService(repo, securestore.NewStore(newFakeSecretRepo(), covCipher(t)), t.TempDir()).GetSettings(ctx)
			if err != nil || got.Mode != ModeNone {
				t.Fatalf("got %+v err %v", got, err)
			}
		})
	}
}

func TestUpdateSettingsErrorsCov(t *testing.T) {
	ctx := context.Background()
	if _, err := NewService(nil, nil, t.TempDir()).UpdateSettings(ctx, UpdateSettingsRequest{Mode: ModeNone}); err == nil || !strings.Contains(err.Error(), "repository not available") {
		t.Fatalf("nil repo err %v", err)
	}
	repo := newFakeSettingsRepo()
	cases := []struct {
		name    string
		store   *securestore.Store
		req     UpdateSettingsRequest
		wantErr string
		is      error
	}{
		{"empty browser", nil, UpdateSettingsRequest{Mode: ModeBrowser}, "browser is required", nil},
		{"bad profile", nil, UpdateSettingsRequest{Mode: ModeBrowser, Browser: "firefox", Profile: "-p"}, "dash", nil},
		{"cookie no store", nil, UpdateSettingsRequest{Mode: ModeCookieFile}, "", ErrNoCookieFile},
		{"cookie unavailable store", securestore.NewStore(nil, nil), UpdateSettingsRequest{Mode: ModeCookieFile}, "", ErrNoCookieFile},
		{"cookie has error", securestore.NewStore(&errorSecretRepo{fakeSecretRepo: *newFakeSecretRepo(), hasErr: errors.New("has boom")}, covCipher(t)), UpdateSettingsRequest{Mode: ModeCookieFile}, "has boom", nil},
		{"invalid mode", nil, UpdateSettingsRequest{Mode: "other"}, "", ErrInvalidMode},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewService(repo, tc.store, t.TempDir()).UpdateSettings(ctx, tc.req)
			if got != nil || err == nil {
				t.Fatalf("got %+v err %v", got, err)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("err %v, want %v", err, tc.is)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err %v, want %q", err, tc.wantErr)
			}
		})
	}
	if _, ok := repo.settings[SettingKeyMediaAuth]; ok {
		t.Fatal("failed updates must not persist anything")
	}

	setFail := &errorSettingsRepo{fakeSettingsRepo: *newFakeSettingsRepo(), setErr: errors.New("locked")}
	if _, err := NewService(setFail, nil, t.TempDir()).UpdateSettings(ctx, UpdateSettingsRequest{}); err == nil || !strings.Contains(err.Error(), "failed to persist") {
		t.Fatalf("set err %v", err)
	}

	// Empty mode is persisted as none, with no store reporting no cookie.
	got, err := NewService(repo, nil, t.TempDir()).UpdateSettings(ctx, UpdateSettingsRequest{Mode: ""})
	if err != nil || got.Mode != ModeNone || got.HasCookieFile || repo.settings[SettingKeyMediaAuth] != `{"mode":"none"}` {
		t.Fatalf("got %+v err %v stored %q", got, err, repo.settings[SettingKeyMediaAuth])
	}
}

func TestImportCookiesCov(t *testing.T) {
	ctx := context.Background()
	if _, err := NewService(nil, nil, t.TempDir()).ImportCookies(ctx, []byte(validNetscapeSample)); !errors.Is(err, ErrSecretStorageUnavailable) {
		t.Fatalf("nil store err %v", err)
	}
	if _, err := NewService(nil, securestore.NewStore(newFakeSecretRepo(), nil), t.TempDir()).ImportCookies(ctx, []byte(validNetscapeSample)); !errors.Is(err, ErrSecretStorageUnavailable) {
		t.Fatalf("no cipher err %v", err)
	}
	store := securestore.NewStore(newFakeSecretRepo(), covCipher(t))
	if _, err := NewService(nil, store, t.TempDir()).ImportCookies(ctx, []byte("garbage")); err == nil || !strings.Contains(err.Error(), "invalid cookie file format") {
		t.Fatalf("invalid data err %v", err)
	}
	failing := securestore.NewStore(&putFailSecretRepo{fakeSecretRepo: *newFakeSecretRepo(), setErr: errors.New("write fail")}, covCipher(t))
	if _, err := NewService(nil, failing, t.TempDir()).ImportCookies(ctx, []byte(validNetscapeSample)); err == nil || !strings.Contains(err.Error(), "write fail") {
		t.Fatalf("put err %v", err)
	}

	got, err := NewService(nil, store, t.TempDir()).ImportCookies(ctx, []byte(validNetscapeSample))
	if err != nil || got.Mode != ModeNone || !got.HasCookieFile {
		t.Fatalf("no repo got %+v err %v", got, err)
	}
	repo := newFakeSettingsRepo()
	repo.settings[SettingKeyMediaAuth] = `{"mode":"browser","browser":"edge","profile":"Work"}`
	got, err = NewService(repo, store, t.TempDir()).ImportCookies(ctx, []byte(validNetscapeSample))
	if err != nil || got.Mode != ModeBrowser || got.Browser != "edge" || got.Profile != "Work" || !got.HasCookieFile {
		t.Fatalf("browser got %+v err %v", got, err)
	}
}

func TestDeleteCookiesCov(t *testing.T) {
	ctx := context.Background()
	if _, err := NewService(nil, nil, t.TempDir()).DeleteCookies(ctx); !errors.Is(err, ErrSecretStorageUnavailable) {
		t.Fatalf("nil store err %v", err)
	}
	store := securestore.NewStore(newFakeSecretRepo(), covCipher(t))
	got, err := NewService(nil, store, t.TempDir()).DeleteCookies(ctx)
	if err != nil || got.Mode != ModeNone || got.HasCookieFile {
		t.Fatalf("no repo got %+v err %v", got, err)
	}
	getFail := &errorSettingsRepo{fakeSettingsRepo: *newFakeSettingsRepo(), getErr: errors.New("read fail")}
	if _, err := NewService(getFail, store, t.TempDir()).DeleteCookies(ctx); err == nil || !strings.Contains(err.Error(), "read fail") {
		t.Fatalf("get err %v", err)
	}
	repo := newFakeSettingsRepo()
	repo.settings[SettingKeyMediaAuth] = "{broken"
	got, err = NewService(repo, store, t.TempDir()).DeleteCookies(ctx)
	if err != nil || got.Mode != ModeNone {
		t.Fatalf("broken json got %+v err %v", got, err)
	}
	repo.settings[SettingKeyMediaAuth] = `{"mode":"browser","browser":"firefox"}`
	got, err = NewService(repo, store, t.TempDir()).DeleteCookies(ctx)
	if err != nil || got.Mode != ModeBrowser || got.Browser != "firefox" {
		t.Fatalf("browser got %+v err %v", got, err)
	}
	if repo.settings[SettingKeyMediaAuth] != `{"mode":"browser","browser":"firefox"}` {
		t.Fatalf("browser settings must be untouched: %q", repo.settings[SettingKeyMediaAuth])
	}
}

func TestPrepareAuthArgsCov(t *testing.T) {
	ctx := context.Background()
	t.Run("settings error", func(t *testing.T) {
		repo := &errorSettingsRepo{fakeSettingsRepo: *newFakeSettingsRepo(), getErr: errors.New("db")}
		args, cleanup, err := NewService(repo, nil, t.TempDir()).PrepareAuthArgs(ctx)
		if err == nil || args != nil || cleanup == nil {
			t.Fatalf("args %v err %v", args, err)
		}
		cleanup()
	})
	for _, tc := range []struct {
		name, raw, wantErr string
		wantArgs           []string
	}{
		{"stored bad browser", `{"mode":"browser","browser":"netscape"}`, "invalid browser configuration", nil},
		{"stored bad profile", `{"mode":"browser","browser":"chrome","profile":"-x"}`, "invalid browser profile", nil},
		{"browser with profile", `{"mode":"browser","browser":" Chrome ","profile":"Profile 1"}`, "", []string{"--cookies-from-browser", "chrome:Profile 1"}},
		{"browser without profile", `{"mode":"browser","browser":"safari"}`, "", []string{"--cookies-from-browser", "safari"}},
		{"none", `{"mode":"none"}`, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeSettingsRepo()
			repo.settings[SettingKeyMediaAuth] = tc.raw
			args, cleanup, err := NewService(repo, nil, t.TempDir()).PrepareAuthArgs(ctx)
			if cleanup == nil {
				t.Fatal("cleanup must never be nil")
			}
			cleanup()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || args != nil {
					t.Fatalf("args %v err %v", args, err)
				}
				return
			}
			if err != nil || strings.Join(args, "|") != strings.Join(tc.wantArgs, "|") {
				t.Fatalf("args %v err %v", args, err)
			}
		})
	}
}

func cookieModeRepo() *fakeSettingsRepo {
	repo := newFakeSettingsRepo()
	repo.settings[SettingKeyMediaAuth] = `{"mode":"cookie_file"}`
	return repo
}

func TestPrepareAuthArgsCookieFileCov(t *testing.T) {
	ctx := context.Background()
	t.Run("success and idempotent cleanup", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "auth")
		store := securestore.NewStore(newFakeSecretRepo(), covCipher(t))
		svc := NewService(cookieModeRepo(), store, dir)
		if _, err := svc.ImportCookies(ctx, []byte(validNetscapeSample)); err != nil {
			t.Fatal(err)
		}
		args, cleanup, err := svc.PrepareAuthArgs(ctx)
		if err != nil || len(args) != 2 || args[0] != "--cookies" {
			t.Fatalf("args %v err %v", args, err)
		}
		name := filepath.Base(args[1])
		if filepath.Dir(args[1]) != dir || !strings.HasPrefix(name, TempCookiePrefix) || !strings.HasSuffix(name, TempCookieSuffix) || len(name) != len(TempCookiePrefix)+32+len(TempCookieSuffix) {
			t.Fatalf("temp path %q", args[1])
		}
		data, err := os.ReadFile(args[1])
		if err != nil || string(data) != validNetscapeSample {
			t.Fatalf("data %q err %v", data, err)
		}
		cleanup()
		cleanup()
		if _, err := os.Stat(args[1]); !os.IsNotExist(err) {
			t.Fatal("cleanup must delete the temp cookie file")
		}
	})
	t.Run("store unavailable", func(t *testing.T) {
		secrets := newFakeSecretRepo()
		secrets.secrets[key(SecretScope, SecretOwner, SecretField)] = []byte("sealed")
		_, _, err := NewService(cookieModeRepo(), securestore.NewStore(secrets, nil), t.TempDir()).PrepareAuthArgs(ctx)
		if err == nil || err.Error() != "imported cookies are unavailable" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("decrypt failure", func(t *testing.T) {
		secrets := newFakeSecretRepo()
		secrets.secrets[key(SecretScope, SecretOwner, SecretField)] = []byte("definitely not a valid ciphertext")
		_, _, err := NewService(cookieModeRepo(), securestore.NewStore(secrets, covCipher(t)), t.TempDir()).PrepareAuthArgs(ctx)
		if err == nil || !strings.Contains(err.Error(), "could not be decrypted") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("empty secret", func(t *testing.T) {
		secrets := newFakeSecretRepo()
		secrets.secrets[key(SecretScope, SecretOwner, SecretField)] = []byte{}
		_, _, err := NewService(cookieModeRepo(), securestore.NewStore(secrets, covCipher(t)), t.TempDir()).PrepareAuthArgs(ctx)
		if err == nil || err.Error() != "imported cookies are unavailable" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("temp dir cannot be created", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := securestore.NewStore(newFakeSecretRepo(), covCipher(t))
		svc := NewService(cookieModeRepo(), store, filepath.Join(blocker, "auth"))
		if _, err := svc.ImportCookies(ctx, []byte(validNetscapeSample)); err != nil {
			t.Fatal(err)
		}
		args, _, err := svc.PrepareAuthArgs(ctx)
		if err == nil || args != nil || !strings.Contains(err.Error(), "failed to create auth temp dir") {
			t.Fatalf("args %v err %v", args, err)
		}
	})
}

func TestCleanupStaleTempFilesCov(t *testing.T) {
	if err := NewService(nil, nil, filepath.Join(t.TempDir(), "missing")).CleanupStaleTempFiles(); err != nil {
		t.Fatalf("missing dir err %v", err)
	}
	file := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewService(nil, nil, file).CleanupStaleTempFiles(); err == nil || !strings.Contains(err.Error(), "failed to read auth temp dir") {
		t.Fatalf("file dir err %v", err)
	}

	dir := t.TempDir()
	stale := filepath.Join(dir, TempCookiePrefix+"abc"+TempCookieSuffix)
	keepers := []string{
		filepath.Join(dir, "other.txt"),
		filepath.Join(dir, TempCookiePrefix+"abc.log"),
	}
	for _, p := range append([]string{stale}, keepers...) {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	subdir := filepath.Join(dir, TempCookiePrefix+"dir"+TempCookieSuffix)
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := NewService(nil, nil, dir).CleanupStaleTempFiles(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale cookie file must be removed")
	}
	for _, p := range append(keepers, subdir) {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s must be kept: %v", p, err)
		}
	}
}

func TestNormalizeCookieFileExtraCov(t *testing.T) {
	if _, err := ValidateBrowser("   "); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("err %v", err)
	}
	if _, err := NormalizeCookieFile([]byte("\xef\xbb\xbf \r\n\t")); err == nil || err.Error() != "cookie file is empty" {
		t.Fatalf("BOM whitespace err %v", err)
	}
	if _, err := NormalizeCookieFile([]byte("# HTTP Cookie File\n# only comments\n\n")); err == nil || !strings.Contains(err.Error(), "no cookie entries") {
		t.Fatalf("no entries err %v", err)
	}
	out, err := NormalizeCookieFile([]byte("\r\n# http cookie file\r\n.example.com\tTRUE\t/\tFALSE\t0\tname\tvalue"))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "# HTTP Cookie File\n.example.com\tTRUE\t/\tFALSE\t0\tname\tvalue\n" {
		t.Fatalf("out %q", out)
	}
}
