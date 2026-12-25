package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"downloader/internal/securestore"
	"downloader/internal/settings"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

type covSettingsRepo map[string]string

func (r covSettingsRepo) Get(_ context.Context, k string) (string, error) { return r[k], nil }
func (r covSettingsRepo) Set(_ context.Context, k, v string) error        { r[k] = v; return nil }

type covFailSecrets struct{}

func (covFailSecrets) GetSecret(context.Context, string, string, string) ([]byte, error) {
	return nil, errors.New("x")
}
func (covFailSecrets) SetSecret(context.Context, string, string, string, []byte) error {
	return errors.New("x")
}
func (covFailSecrets) DeleteSecret(context.Context, string, string, string) error {
	return errors.New("x")
}
func (covFailSecrets) HasSecret(context.Context, string, string, string) (bool, error) {
	return false, errors.New("has failed")
}
func (covFailSecrets) CountSecrets(context.Context) (int, error) { return 0, nil }
func (covFailSecrets) GetAllSecrets(context.Context) ([]securestore.EncryptedRecord, error) {
	return nil, nil
}

type covFreeSpace struct {
	free map[string]int64
	errs map[string]error
	def  int64
}

func (f *covFreeSpace) FreeBytes(p string) (int64, error) {
	p = filepath.Clean(p)
	if err := f.errs[p]; err != nil {
		return 0, err
	}
	if v, ok := f.free[p]; ok {
		return v, nil
	}
	return f.def, nil
}

func clearStorageEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"DOWNLOAD_DIR", "TEMP_DIR", "MIN_FREE_SPACE_BYTES", "DEFAULT_CONFLICT_POLICY", "QBIT_PASSWORD"} {
		t.Setenv(k, "")
	}
}

func openCovDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "cat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE categories (id TEXT PRIMARY KEY, name TEXT NOT NULL COLLATE NOCASE,
		directory TEXT NOT NULL, created_at DATETIME NOT NULL, updated_at DATETIME NOT NULL);
		CREATE UNIQUE INDEX idx_categories_name ON categories(name COLLATE NOCASE);`); err != nil {
		t.Fatal(err)
	}
	return db
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// ---------------------------------------------------------------------------
// model / disk space
// ---------------------------------------------------------------------------

func TestCov_ValidConflictPolicy(t *testing.T) {
	for p, want := range map[FilenameConflictPolicy]bool{
		ConflictPolicyRename: true, ConflictPolicyOverwrite: true, ConflictPolicyFail: true,
		ConflictPolicyEngineManaged: true, "": false, "merge": false,
	} {
		if got := ValidConflictPolicy(p); got != want {
			t.Errorf("ValidConflictPolicy(%q) = %v", p, got)
		}
	}
}

func TestCov_OSFreeSpaceProvider(t *testing.T) {
	p := NewOSFreeSpaceProvider()
	if _, err := p.FreeBytes(""); err == nil || !strings.Contains(err.Error(), "empty path") {
		t.Errorf("empty err = %v", err)
	}
	if free, err := p.FreeBytes(t.TempDir()); err != nil || free <= 0 {
		t.Errorf("temp dir free = %d, %v", free, err)
	}
	if _, err := p.FreeBytes(filepath.Join(t.TempDir(), "does", "not", "exist")); err == nil {
		t.Error("expected error for missing path")
	}
	if _, err := p.FreeBytes("bad\x00path"); err == nil {
		t.Error("expected error for NUL path")
	}
}

// ---------------------------------------------------------------------------
// category repository
// ---------------------------------------------------------------------------

func TestCov_CategoryRepositoryValidationAndConflicts(t *testing.T) {
	ctx := context.Background()
	repo := NewSQLiteCategoryRepository(openCovDB(t))

	for _, c := range []Category{{Name: " ", Directory: "d"}, {Name: strings.Repeat("n", 81), Directory: "d"}, {Name: "ok", Directory: "  "}} {
		c := c
		if err := repo.Create(ctx, &c); err == nil {
			t.Errorf("Create(%q,%q) expected validation error", c.Name, c.Directory)
		}
	}

	created := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	a := &Category{ID: "fixed-id", Name: "  Movies ", Directory: " /m ", CreatedAt: created}
	if err := repo.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if a.Name != "Movies" || a.Directory != "/m" || !a.CreatedAt.Equal(created) || a.UpdatedAt.IsZero() {
		t.Errorf("created = %+v", a)
	}
	if err := repo.Create(ctx, &Category{Name: "movies", Directory: "/x"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("duplicate create err = %v", err)
	}
	b := &Category{Name: "Music", Directory: "/mu"}
	if err := repo.Create(ctx, b); err != nil || b.ID == "" {
		t.Fatalf("create b: %v id=%q", err, b.ID)
	}

	got, err := repo.GetByName(ctx, "  MUSIC ")
	if err != nil || got == nil || got.ID != b.ID {
		t.Fatalf("GetByName = %+v, %v", got, err)
	}
	if got, err := repo.GetByName(ctx, "nope"); err != nil || got != nil {
		t.Errorf("GetByName missing = %+v, %v", got, err)
	}

	for _, u := range []Category{{ID: b.ID, Name: "", Directory: "d"}, {ID: b.ID, Name: "x", Directory: ""}} {
		u := u
		if err := repo.Update(ctx, &u); err == nil {
			t.Errorf("Update(%+v) expected validation error", u)
		}
	}
	if err := repo.Update(ctx, &Category{ID: b.ID, Name: "MOVIES", Directory: "/d"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("update conflict err = %v", err)
	}
	if err := repo.Update(ctx, &Category{ID: "missing", Name: "Other", Directory: "/d"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("update missing err = %v", err)
	}
	if err := repo.Update(ctx, &Category{ID: b.ID, Name: " Tunes ", Directory: " /t "}); err != nil {
		t.Fatal(err)
	}
	list, err := repo.List(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "Movies" || list[1].Name != "Tunes" || list[1].Directory != "/t" {
		t.Fatalf("List = %+v, %v", list, err)
	}

	// Delete without a jobs table, then a missing id.
	if err := repo.Delete(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(ctx, b.ID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("delete missing err = %v", err)
	}
}

func TestCov_CategoryRepositoryDBErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("scan errors on NULL columns", func(t *testing.T) {
		db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "loose.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		// A schema without NOT NULL constraints lets a NULL reach Scan into a string field.
		if _, err := db.Exec(`CREATE TABLE categories (id TEXT, name TEXT, directory TEXT, created_at DATETIME, updated_at DATETIME);
			INSERT INTO categories VALUES ('bad', 'Bad', NULL, NULL, NULL);`); err != nil {
			t.Fatal(err)
		}
		repo := NewSQLiteCategoryRepository(db)
		if _, err := repo.GetByID(ctx, "bad"); err == nil || !strings.Contains(err.Error(), "get category by id") {
			t.Errorf("GetByID err = %v", err)
		}
		if _, err := repo.GetByName(ctx, "bad"); err == nil || !strings.Contains(err.Error(), "get category by name") {
			t.Errorf("GetByName err = %v", err)
		}
		if _, err := repo.List(ctx); err == nil || !strings.Contains(err.Error(), "scan category") {
			t.Errorf("List err = %v", err)
		}
	})

	t.Run("missing table", func(t *testing.T) {
		db := openCovDB(t)
		if _, err := db.Exec(`DROP TABLE categories`); err != nil {
			t.Fatal(err)
		}
		repo := NewSQLiteCategoryRepository(db)
		if err := repo.Create(ctx, &Category{Name: "a", Directory: "d"}); err == nil || !strings.Contains(err.Error(), "insert category") {
			t.Errorf("Create err = %v", err)
		}
		if _, err := repo.List(ctx); err == nil || !strings.Contains(err.Error(), "list categories") {
			t.Errorf("List err = %v", err)
		}
		if err := repo.Update(ctx, &Category{ID: "x", Name: "a", Directory: "d"}); err == nil || !strings.Contains(err.Error(), "update category") {
			t.Errorf("Update err = %v", err)
		}
		if err := repo.Delete(ctx, "x"); err == nil || !strings.Contains(err.Error(), "delete category") {
			t.Errorf("Delete err = %v", err)
		}
	})

	t.Run("jobs table without category column", func(t *testing.T) {
		db := openCovDB(t)
		if _, err := db.Exec(`CREATE TABLE jobs (id TEXT)`); err != nil {
			t.Fatal(err)
		}
		repo := NewSQLiteCategoryRepository(db)
		if err := repo.Delete(ctx, "x"); err == nil || !strings.Contains(err.Error(), "clear job category references") {
			t.Errorf("Delete err = %v", err)
		}
	})

	t.Run("closed database", func(t *testing.T) {
		db := openCovDB(t)
		db.Close()
		repo := NewSQLiteCategoryRepository(db)
		if err := repo.Delete(ctx, "x"); err == nil || !strings.Contains(err.Error(), "begin delete category tx") {
			t.Errorf("Delete err = %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// conflict helpers
// ---------------------------------------------------------------------------

func TestCov_SplitFilenameExt(t *testing.T) {
	cases := []struct{ in, base, ext string }{
		{"video.mp4", "video", ".mp4"},
		{"archive.TAR.GZ", "archive", ".TAR.GZ"},
		{"a.tar.bz2", "a", ".tar.bz2"},
		{"a.tar.xz", "a", ".tar.xz"},
		{"a.tar.zst", "a", ".tar.zst"},
		{"README", "README", ""},
		{"x.y.z", "x.y", ".z"},
	}
	for _, c := range cases {
		if b, e := SplitFilenameExt(c.in); b != c.base || e != c.ext {
			t.Errorf("SplitFilenameExt(%q) = %q,%q want %q,%q", c.in, b, e, c.base, c.ext)
		}
	}
}

func TestCov_GenerateUniqueFilenameAndResolveFinalPath(t *testing.T) {
	dir := t.TempDir()
	if got := GenerateUniqueFilename(dir, "f.tar.gz"); got != "f.tar.gz" {
		t.Errorf("free name = %q", got)
	}
	writeFile(t, filepath.Join(dir, "f.tar.gz"), "a")
	writeFile(t, filepath.Join(dir, "f (1).tar.gz"), "b")
	if got := GenerateUniqueFilename(dir, "f.tar.gz"); got != "f (2).tar.gz" {
		t.Errorf("unique name = %q", got)
	}

	src := filepath.Join(t.TempDir(), "f.tar.gz")
	cases := []struct {
		policy  FilenameConflictPolicy
		want    string
		wantErr error
	}{
		{ConflictPolicyFail, "", ErrFileConflict},
		{ConflictPolicyOverwrite, filepath.Join(dir, "f.tar.gz"), nil},
		{ConflictPolicyRename, filepath.Join(dir, "f (2).tar.gz"), nil},
		{ConflictPolicyEngineManaged, filepath.Join(dir, "f (2).tar.gz"), nil},
		{"", filepath.Join(dir, "f (2).tar.gz"), nil},
	}
	svc := NewStorageService(nil, nil, &covFreeSpace{}, dir, dir)
	for _, c := range cases {
		got, err := svc.ResolveFinalPath(src, dir, c.policy)
		if !errors.Is(err, c.wantErr) || got != c.want {
			t.Errorf("policy %q: got %q, %v want %q, %v", c.policy, got, err, c.want, c.wantErr)
		}
	}
	if got, err := ResolveFinalPath(filepath.Join(dir, "new.bin"), dir, ConflictPolicyFail); err != nil || got != filepath.Join(dir, "new.bin") {
		t.Errorf("non-conflicting fail policy = %q %v", got, err)
	}
}

func TestCov_WorkDirMarkers(t *testing.T) {
	base := t.TempDir()

	if _, _, err := InspectWorkDirMarker("", "j"); err == nil {
		t.Error("Inspect empty path should fail")
	}
	if err := WriteWorkDirMarker("", "j"); !errors.Is(err, ErrStorageError) {
		t.Errorf("Write empty err = %v", err)
	}
	if err := ValidateWorkDirMarker("", "j"); err == nil {
		t.Error("Validate empty should fail")
	}

	// Fresh directory: created and marked.
	wd := filepath.Join(base, "fresh", "j1")
	if err := WriteWorkDirMarker(wd, "j1"); err != nil {
		t.Fatal(err)
	}
	if st, id, err := InspectWorkDirMarker(wd, "j1"); st != MarkerMatches || id != "j1" || err != nil {
		t.Errorf("inspect = %v %q %v", st, id, err)
	}
	if err := ValidateWorkDirMarker(wd, "j1"); err != nil {
		t.Errorf("validate = %v", err)
	}
	// Re-writing with the same job is idempotent.
	if err := WriteWorkDirMarker(wd, "j1"); err != nil {
		t.Errorf("rewrite = %v", err)
	}
	if st, id, _ := InspectWorkDirMarker(wd, "other"); st != MarkerMismatch || id != "j1" {
		t.Errorf("mismatch inspect = %v %q", st, id)
	}
	if err := WriteWorkDirMarker(wd, "other"); !errors.Is(err, ErrStorageError) || !strings.Contains(err.Error(), "owned by another job") {
		t.Errorf("foreign marker err = %v", err)
	}
	if readFile(t, filepath.Join(wd, WorkDirMarkerFilename)) != "j1\n" {
		t.Error("foreign marker was overwritten")
	}
	if err := ValidateWorkDirMarker(wd, "other"); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("validate mismatch = %v", err)
	}

	// Existing empty directory without marker is adopted.
	empty := filepath.Join(base, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteWorkDirMarker(empty, "j2"); err != nil {
		t.Errorf("empty dir adopt = %v", err)
	}
	// Existing directory with unowned files is refused.
	dirty := filepath.Join(base, "dirty")
	writeFile(t, filepath.Join(dirty, "foreign.bin"), "x")
	if err := WriteWorkDirMarker(dirty, "j3"); !errors.Is(err, ErrStorageError) || !strings.Contains(err.Error(), "unowned files") {
		t.Errorf("dirty dir err = %v", err)
	}
	if err := ValidateWorkDirMarker(dirty, "j3"); err == nil || !strings.Contains(err.Error(), "missing or unreadable") {
		t.Errorf("validate missing = %v", err)
	}
	// Path is a file.
	file := filepath.Join(base, "file")
	writeFile(t, file, "x")
	if err := WriteWorkDirMarker(file, "j"); !errors.Is(err, ErrStorageError) || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("file path err = %v", err)
	}
	// Parent is a file: cannot be created.
	if err := WriteWorkDirMarker(filepath.Join(file, "sub"), "j"); !errors.Is(err, ErrStorageError) {
		t.Errorf("uncreatable err = %v", err)
	}
	// Marker path is a directory: unreadable marker.
	odd := filepath.Join(base, "odd")
	if err := os.MkdirAll(filepath.Join(odd, WorkDirMarkerFilename), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InspectWorkDirMarker(odd, "j"); err == nil {
		t.Error("inspect with directory marker should fail")
	}
	if err := WriteWorkDirMarker(odd, "j"); !errors.Is(err, ErrStorageError) || !strings.Contains(err.Error(), "read workdir marker") {
		t.Errorf("write with directory marker err = %v", err)
	}
	// Invalid path characters produce a stat error.
	if err := WriteWorkDirMarker("bad\x00path", "j"); !errors.Is(err, ErrStorageError) {
		t.Errorf("NUL path err = %v", err)
	}
}

func TestCov_MoveOrCopyFileExact(t *testing.T) {
	t.Run("same path is a no-op", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "a")
		writeFile(t, p, "x")
		if err := MoveOrCopyFileExact(p, p, false); err != nil || readFile(t, p) != "x" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("destination parent is a file", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		writeFile(t, src, "x")
		writeFile(t, filepath.Join(dir, "blk"), "x")
		if err := MoveOrCopyFileExact(src, filepath.Join(dir, "blk", "dst"), true); err == nil || !strings.Contains(err.Error(), "mkdir dst dir") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("existing destination without overwrite", func(t *testing.T) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		writeFile(t, src, "new")
		writeFile(t, dst, "old")
		if err := MoveOrCopyFileExact(src, dst, false); !errors.Is(err, ErrFileConflict) {
			t.Fatalf("err = %v", err)
		}
		if readFile(t, dst) != "old" || readFile(t, src) != "new" {
			t.Fatal("files modified on conflict")
		}
	})
	t.Run("rename failure falls back to copy", func(t *testing.T) {
		restore := SetRenameFuncForTest(func(a, b string) error {
			if strings.Contains(b, ".tmp-") || strings.Contains(a, ".tmp-") {
				return os.Rename(a, b)
			}
			return errors.New("EXDEV")
		})
		defer restore()
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "out", "dst")
		writeFile(t, src, "payload")
		if err := MoveOrCopyFileExact(src, dst, false); err != nil {
			t.Fatal(err)
		}
		if readFile(t, dst) != "payload" || exists(src) {
			t.Fatal("copy fallback did not move the file")
		}
	})
	t.Run("missing source after failed rename", func(t *testing.T) {
		restore := SetRenameFuncForTest(func(string, string) error { return errors.New("EXDEV") })
		defer restore()
		dir := t.TempDir()
		err := MoveOrCopyFileExact(filepath.Join(dir, "missing"), filepath.Join(dir, "dst"), true)
		if err == nil || !strings.Contains(err.Error(), "open src file") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("refused replacement keeps both files", func(t *testing.T) {
		restore := SetRenameFuncForTest(func(string, string) error { return errors.New("denied") })
		defer restore()
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		writeFile(t, src, "new")
		writeFile(t, dst, "old")
		err := MoveOrCopyFileExact(src, dst, true)
		if err == nil || !strings.Contains(err.Error(), "replace ") {
			t.Fatalf("err = %v", err)
		}
		if readFile(t, dst) != "old" || readFile(t, src) != "new" {
			t.Fatal("data changed after a refused replacement")
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Errorf("temp file left behind: %s", e.Name())
			}
		}
	})
	t.Run("MoveOrCopyFile overwrites", func(t *testing.T) {
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		writeFile(t, src, "new")
		writeFile(t, dst, "old")
		if err := MoveOrCopyFile(src, dst); err != nil {
			t.Fatal(err)
		}
		if readFile(t, dst) != "new" || exists(src) {
			t.Fatal("overwrite failed")
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 1 {
			t.Errorf("leftover files: %v", entries)
		}
	})
}

func TestCov_TestHooksNilRestoresDefaults(t *testing.T) {
	restoreR := SetRenameFuncForTest(nil)
	restoreA := SetRemoveAllFuncForTest(nil)
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	writeFile(t, a, "x")
	if err := renameFunc(a, filepath.Join(dir, "b")); err != nil || !exists(filepath.Join(dir, "b")) {
		t.Errorf("default rename broken: %v", err)
	}
	if err := removeAllFunc(filepath.Join(dir, "b")); err != nil || exists(filepath.Join(dir, "b")) {
		t.Errorf("default removeAll broken: %v", err)
	}
	restoreR()
	restoreA()
}

// ---------------------------------------------------------------------------
// StorageService
// ---------------------------------------------------------------------------

func TestCov_EffectiveDefaults(t *testing.T) {
	ctx := context.Background()
	clearStorageEnv(t)
	base := t.TempDir()

	t.Run("no settings service", func(t *testing.T) {
		s := NewStorageService(nil, nil, nil, filepath.Join(base, "dl"), filepath.Join(base, "data"))
		if _, ok := s.freeSpaceProvider.(*OSFreeSpaceProvider); !ok {
			t.Error("nil free-space provider should default to the OS provider")
		}
		dl, tmp, min, pol := s.getEffectiveDefaults(ctx)
		if dl != filepath.Join(base, "dl") || tmp != filepath.Join(base, "data", "tmp") || min != 1<<30 || pol != ConflictPolicyRename {
			t.Errorf("defaults = %q %q %d %q", dl, tmp, min, pol)
		}
		if s.GetEffectiveDefaultDownloadDir(ctx) != dl {
			t.Error("GetEffectiveDefaultDownloadDir mismatch")
		}
	})
	t.Run("settings values win", func(t *testing.T) {
		repo := covSettingsRepo{
			settings.KeyDefaultDownloadDirectory: filepath.Join(base, "sdl"),
			settings.KeyTemporaryDirectory:       filepath.Join(base, "stmp"),
			settings.KeyMinimumFreeSpaceBytes:    "5",
			settings.KeyDefaultConflictPolicy:    "fail",
		}
		ss := settings.NewSettingsService(repo, base, base)
		s := NewStorageService(nil, ss, &covFreeSpace{}, filepath.Join(base, "dl"), base)
		dl, tmp, min, pol := s.getEffectiveDefaults(ctx)
		if dl != filepath.Join(base, "sdl") || tmp != filepath.Join(base, "stmp") || min != 5 || pol != ConflictPolicyFail {
			t.Errorf("settings defaults = %q %q %d %q", dl, tmp, min, pol)
		}
	})
	t.Run("settings failure falls back", func(t *testing.T) {
		c, _ := securestore.NewCipher(bytes.Repeat([]byte{1}, 32))
		ss := settings.NewSettingsService(covSettingsRepo{}, base, base, securestore.NewStore(covFailSecrets{}, c))
		if _, err := ss.GetSettings(ctx); err == nil {
			t.Fatal("precondition: settings should fail")
		}
		s := NewStorageService(nil, ss, &covFreeSpace{}, filepath.Join(base, "dl"), base)
		dl, _, min, pol := s.getEffectiveDefaults(ctx)
		if dl != filepath.Join(base, "dl") || min != 1<<30 || pol != ConflictPolicyRename {
			t.Errorf("fallback defaults = %q %d %q", dl, min, pol)
		}
	})
}

type covCatRepo struct {
	cats map[string]*Category
	err  error
}

func (r *covCatRepo) Create(context.Context, *Category) error { return nil }
func (r *covCatRepo) GetByID(_ context.Context, id string) (*Category, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.cats[id], nil
}
func (r *covCatRepo) GetByName(context.Context, string) (*Category, error) { return nil, nil }
func (r *covCatRepo) List(context.Context) ([]Category, error)             { return nil, nil }
func (r *covCatRepo) Update(context.Context, *Category) error              { return nil }
func (r *covCatRepo) Delete(context.Context, string) error                 { return nil }

func TestCov_ResolveDestination(t *testing.T) {
	ctx := context.Background()
	clearStorageEnv(t)
	base := t.TempDir()
	def := filepath.Join(base, "dl")
	abs := filepath.Join(base, "abs")
	cats := &covCatRepo{cats: map[string]*Category{
		"abs": {ID: "abs", Directory: " " + abs + " "},
		"rel": {ID: "rel", Directory: "music"},
		"esc": {ID: "esc", Directory: "../../outside"},
	}}
	s := NewStorageService(cats, nil, &covFreeSpace{}, def, base)

	cases := []struct {
		name, cat, dest string
		policy          FilenameConflictPolicy
		work            bool
		wantDest        string
		wantCat         string
		wantPolicy      FilenameConflictPolicy
		wantErr         error
	}{
		{"both given", "abs", "x", "", false, "", "", "", ErrInvalidStorageSelection},
		{"default", "", "", "", false, def, "", ConflictPolicyRename, nil},
		{"dot custom", "", " . ", "", false, "", "", "", ErrInvalidDestination},
		{"escaping custom", "", "../x", "", false, "", "", "", ErrInvalidDestination},
		{"relative custom", "", "sub/dir", ConflictPolicyFail, false, filepath.Join(def, "sub", "dir"), "", ConflictPolicyFail, nil},
		{"absolute custom", "", abs, ConflictPolicyOverwrite, true, abs, "", ConflictPolicyOverwrite, nil},
		{"absolute category", "abs", "", "", false, abs, "abs", ConflictPolicyRename, nil},
		{"relative category", "rel", "", "", false, filepath.Join(def, "music"), "rel", ConflictPolicyRename, nil},
		{"escaping category", "esc", "", "", false, "", "", "", ErrInvalidDestination},
		{"missing category", "nope", "", "", false, "", "", "", ErrCategoryNotFound},
		{"invalid policy", "", "", "merge", false, "", "", "", ErrInvalidDestination},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := s.ResolveDestination(ctx, c.cat, c.dest, c.policy, "job-1", c.work)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) || res != nil {
					t.Fatalf("got %+v, %v; want %v", res, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.DestinationDir != c.wantDest || res.CategoryID != c.wantCat || res.ConflictPolicy != c.wantPolicy {
				t.Errorf("res = %+v", res)
			}
			wantWork := ""
			if c.work {
				wantWork = filepath.Join(base, "tmp", "job-1")
			}
			if res.WorkDir != wantWork {
				t.Errorf("WorkDir = %q, want %q", res.WorkDir, wantWork)
			}
		})
	}

	cats.err = errors.New("db down")
	if _, err := s.ResolveDestination(ctx, "abs", "", "", "j", false); err == nil || !strings.Contains(err.Error(), "get category failed") {
		t.Errorf("repo error = %v", err)
	}
}

func TestCov_PrepareWorkDir(t *testing.T) {
	s := NewStorageService(nil, nil, &covFreeSpace{}, "", "")
	if err := s.PrepareWorkDir(context.Background(), "j", ""); err != nil {
		t.Errorf("empty workdir = %v", err)
	}
	wd := filepath.Join(t.TempDir(), "w")
	if err := s.PrepareWorkDir(context.Background(), "j", wd); err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkDirMarker(wd, "j"); err != nil {
		t.Errorf("marker not written: %v", err)
	}
}

func TestCov_Preflight(t *testing.T) {
	ctx := context.Background()
	clearStorageEnv(t)
	base := t.TempDir()
	dest := filepath.Join(base, "dest")
	work := filepath.Join(base, "work")
	blocker := filepath.Join(base, "blocker")
	writeFile(t, blocker, "x")
	boom := errors.New("statfs failed")
	const reserve = 1 << 30

	cases := []struct {
		name             string
		dest, work       string
		total, completed int64
		fs               *covFreeSpace
		wantErr          error
		sub              string
	}{
		{"ok with work dir", dest, work, 100, 50, &covFreeSpace{def: reserve + 50}, nil, ""},
		{"completed beyond total", dest, "", 10, 20, &covFreeSpace{def: reserve}, nil, ""},
		{"dest uncreatable", filepath.Join(blocker, "d"), "", 0, 0, &covFreeSpace{def: reserve}, ErrStorageError, "failed to create destination directory"},
		{"dest statfs error", dest, "", 0, 0, &covFreeSpace{errs: map[string]error{dest: boom}}, ErrStorageError, "failed to check free space for"},
		{"dest insufficient", dest, "", 100, 0, &covFreeSpace{def: reserve + 99}, ErrInsufficientDiskSpace, "insufficient free space in " + dest},
		{"work uncreatable", dest, filepath.Join(blocker, "w"), 0, 0, &covFreeSpace{def: reserve}, ErrStorageError, "failed to create work directory"},
		{"work statfs error", dest, work, 0, 0, &covFreeSpace{def: reserve, errs: map[string]error{work: boom}}, ErrStorageError, "failed to check free space for " + work},
		{"work insufficient", dest, work, 10, 0, &covFreeSpace{def: reserve + 10, free: map[string]int64{work: 5}}, ErrInsufficientDiskSpace, "insufficient free space in " + work},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := NewStorageService(nil, nil, c.fs, base, base)
			err := s.Preflight(ctx, c.dest, c.work, c.total, c.completed)
			if c.wantErr == nil {
				if err != nil {
					t.Fatal(err)
				}
				if !exists(c.dest) || (c.work != "" && !exists(c.work)) {
					t.Error("directories not created")
				}
				return
			}
			if !errors.Is(err, c.wantErr) || !strings.Contains(err.Error(), c.sub) {
				t.Fatalf("err = %v, want %v containing %q", err, c.wantErr, c.sub)
			}
		})
	}
}

func TestCov_FinalizeFileAndToPath(t *testing.T) {
	ctx := context.Background()
	s := NewStorageService(nil, nil, &covFreeSpace{}, "", "")
	base := t.TempDir()
	blocker := filepath.Join(base, "blocker")
	writeFile(t, blocker, "x")

	t.Run("FinalizeFile errors", func(t *testing.T) {
		if _, err := s.FinalizeFile(ctx, filepath.Join(base, "missing"), base, ConflictPolicyRename); !errors.Is(err, ErrStorageError) {
			t.Errorf("missing src err = %v", err)
		}
		src := filepath.Join(base, "src1")
		writeFile(t, src, "a")
		if _, err := s.FinalizeFile(ctx, src, filepath.Join(blocker, "d"), ConflictPolicyRename); !errors.Is(err, ErrStorageError) {
			t.Errorf("uncreatable dest err = %v", err)
		}
		dest := filepath.Join(base, "dest")
		writeFile(t, filepath.Join(dest, "src1"), "existing")
		if _, err := s.FinalizeFile(ctx, src, dest, ConflictPolicyFail); !errors.Is(err, ErrFileConflict) {
			t.Errorf("fail policy err = %v", err)
		}
		if err := os.MkdirAll(filepath.Join(base, "dirdest", "src1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := s.FinalizeFile(ctx, src, filepath.Join(base, "dirdest"), ConflictPolicyOverwrite); !errors.Is(err, ErrStorageError) {
			t.Errorf("directory target err = %v", err)
		}
		if !exists(src) {
			t.Error("source removed after failure")
		}
	})

	t.Run("FinalizeFile rename policy", func(t *testing.T) {
		src := filepath.Join(base, "src2")
		writeFile(t, src, "b")
		dest := filepath.Join(base, "dest2")
		writeFile(t, filepath.Join(dest, "src2"), "existing")
		got, err := s.FinalizeFile(ctx, src, dest, ConflictPolicyRename)
		if err != nil || got != filepath.Join(dest, "src2 (1)") || readFile(t, got) != "b" {
			t.Fatalf("got %q %v", got, err)
		}
	})

	t.Run("FinalizeFileToPath", func(t *testing.T) {
		if err := s.FinalizeFileToPath(ctx, filepath.Join(base, "missing"), filepath.Join(base, "x"), false); !errors.Is(err, ErrStorageError) {
			t.Errorf("missing src err = %v", err)
		}
		src := filepath.Join(base, "src3")
		writeFile(t, src, "c")
		if err := s.FinalizeFileToPath(ctx, src, filepath.Join(blocker, "d", "f"), false); !errors.Is(err, ErrStorageError) {
			t.Errorf("uncreatable dest err = %v", err)
		}
		exact := filepath.Join(base, "exact", "out.bin")
		writeFile(t, exact, "old")
		if err := s.FinalizeFileToPath(ctx, src, exact, false); !errors.Is(err, ErrStorageError) || !strings.Contains(err.Error(), "FILE_CONFLICT") {
			t.Errorf("conflict err = %v", err)
		}
		if readFile(t, exact) != "old" || !exists(src) {
			t.Error("conflict modified files")
		}
		if err := s.FinalizeFileToPath(ctx, src, exact, true); err != nil {
			t.Fatal(err)
		}
		if readFile(t, exact) != "c" || exists(src) {
			t.Error("overwrite did not move file")
		}
	})
}

func TestCov_CleanupWorkDir(t *testing.T) {
	ctx := context.Background()
	s := NewStorageService(nil, nil, &covFreeSpace{}, "", "")
	if err := s.CleanupWorkDir(ctx, "j", ""); err != nil {
		t.Errorf("empty = %v", err)
	}
	f := filepath.Join(t.TempDir(), "file")
	writeFile(t, f, "x")
	if err := s.CleanupWorkDir(ctx, "j", f); !errors.Is(err, ErrStorageError) || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("file err = %v", err)
	}
	if !exists(f) {
		t.Error("file removed")
	}
	if err := s.CleanupWorkDir(ctx, "j", "bad\x00path"); !errors.Is(err, ErrStorageError) {
		t.Errorf("stat err = %v", err)
	}
}

func TestCov_CleanupStaleWorkDirs(t *testing.T) {
	ctx := context.Background()
	clearStorageEnv(t)

	t.Run("missing temp dir is fine", func(t *testing.T) {
		s := NewStorageService(nil, nil, &covFreeSpace{}, "", filepath.Join(t.TempDir(), "nodata"))
		if err := s.CleanupStaleWorkDirs(ctx, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unreadable temp dir", func(t *testing.T) {
		// A NUL byte makes ReadDir fail with an error other than "not exist".
		badData := "bad" + string(rune(0)) + "data"
		s := NewStorageService(nil, nil, &covFreeSpace{}, "", badData)
		if err := s.CleanupStaleWorkDirs(ctx, nil); err == nil || !strings.Contains(err.Error(), "read tempDir") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("removes only inactive marked dirs", func(t *testing.T) {
		data := t.TempDir()
		tmp := filepath.Join(data, "tmp")
		writeFile(t, filepath.Join(tmp, "loose-file"), "x")
		writeFile(t, filepath.Join(tmp, "nomarker", "f"), "x")
		writeFile(t, filepath.Join(tmp, "emptymarker", WorkDirMarkerFilename), "  \n")
		writeFile(t, filepath.Join(tmp, "active", WorkDirMarkerFilename), "job-active\n")
		writeFile(t, filepath.Join(tmp, "stale", WorkDirMarkerFilename), "job-stale\n")
		s := NewStorageService(nil, nil, &covFreeSpace{}, "", data)
		if err := s.CleanupStaleWorkDirs(ctx, map[string]bool{"job-active": true}); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]bool{"loose-file": true, "nomarker": true, "emptymarker": true, "active": true, "stale": false} {
			if got := exists(filepath.Join(tmp, name)); got != want {
				t.Errorf("%s exists = %v, want %v", name, got, want)
			}
		}
	})
}
