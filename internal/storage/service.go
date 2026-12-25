package storage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"downloader/internal/settings"
)

var (
	removeAllFunc = os.RemoveAll
)

var (
	ErrInvalidStorageSelection = errors.New("INVALID_STORAGE_SELECTION")
	ErrInvalidDestination      = errors.New("INVALID_DESTINATION")
	ErrCategoryNotFound        = errors.New("CATEGORY_NOT_FOUND")
	ErrCategoryNameConflict    = errors.New("CATEGORY_NAME_CONFLICT")
	ErrInsufficientDiskSpace   = errors.New("INSUFFICIENT_DISK_SPACE")
	ErrFileConflict            = errors.New("FILE_CONFLICT")
	ErrStorageError            = errors.New("STORAGE_ERROR")
)

var _ IStorageService = (*StorageService)(nil)

// StorageService implements IStorageService.
type StorageService struct {
	categoryRepo       ICategoryRepository
	settingsService    *settings.SettingsService
	freeSpaceProvider  IFreeSpaceProvider
	defaultDownloadDir string
	dataDir            string

	volumeOf             func(path string) string // names the drive of a path
	keepsUnfinishedFiles func(dir string) bool
	stagingMu            sync.Mutex // creating a work folder and removing the empty folder it is in
	cleanupMu            sync.Mutex // removing a work folder: the marker goes first, so a second caller would find it missing
}

// NewStorageService creates a new StorageService.
func NewStorageService(catRepo ICategoryRepository, settingsSvc *settings.SettingsService, freeSpace IFreeSpaceProvider, defaultDownloadDir, dataDir string) *StorageService {
	if freeSpace == nil {
		freeSpace = NewOSFreeSpaceProvider()
	}
	return &StorageService{
		categoryRepo:       catRepo,
		settingsService:    settingsSvc,
		freeSpaceProvider:  freeSpace,
		defaultDownloadDir: defaultDownloadDir,
		dataDir:            dataDir,

		volumeOf:             volumeOf,
		keepsUnfinishedFiles: keepsUnfinishedFiles,
	}
}

// GetEffectiveDefaultDownloadDir returns the resolved effective default download directory.
func (s *StorageService) GetEffectiveDefaultDownloadDir(ctx context.Context) string {
	defaultDir, _, _, _ := s.getEffectiveDefaults(ctx)
	return defaultDir
}

func (s *StorageService) getEffectiveDefaults(ctx context.Context) (defaultDir, tempDir string, minFreeSpace int64, defaultPolicy FilenameConflictPolicy) {
	defaultDir = s.defaultDownloadDir
	tempDir = filepath.Join(s.dataDir, "tmp")
	minFreeSpace = 1073741824 // 1 GiB
	defaultPolicy = ConflictPolicyRename

	if s.settingsService != nil {
		appSettings, err := s.settingsService.GetSettings(ctx)
		if err == nil && appSettings != nil {
			if appSettings.Storage.EffectiveDefaultDownloadDirectory != "" {
				defaultDir = appSettings.Storage.EffectiveDefaultDownloadDirectory
			}
			if appSettings.Storage.EffectiveTemporaryDirectory != "" {
				tempDir = appSettings.Storage.EffectiveTemporaryDirectory
			}
			if appSettings.Storage.EffectiveMinimumFreeSpaceBytes >= 0 {
				minFreeSpace = appSettings.Storage.EffectiveMinimumFreeSpaceBytes
			}
			if appSettings.Storage.EffectiveDefaultConflictPolicy != "" {
				defaultPolicy = FilenameConflictPolicy(appSettings.Storage.EffectiveDefaultConflictPolicy)
			}
		}
	}

	absDefault, err := filepath.Abs(defaultDir)
	if err == nil {
		defaultDir = absDefault
	}
	absTemp, err := filepath.Abs(tempDir)
	if err == nil {
		tempDir = absTemp
	}

	return defaultDir, tempDir, minFreeSpace, defaultPolicy
}

// ResolveDestination resolves an immutable StorageResolution for a new job.
func (s *StorageService) ResolveDestination(ctx context.Context, categoryID, customDest string, policy FilenameConflictPolicy, jobID string, needsWorkDir bool) (*StorageResolution, error) {
	categoryID = strings.TrimSpace(categoryID)
	customDest = strings.TrimSpace(customDest)

	if categoryID != "" && customDest != "" {
		return nil, fmt.Errorf("%w: cannot specify both categoryId and custom destinationDir", ErrInvalidStorageSelection)
	}

	effectiveDefaultDir, effectiveTempDir, _, defaultPolicy := s.getEffectiveDefaults(ctx)

	resolvedDest := effectiveDefaultDir
	resolvedCategoryID := ""

	if customDest != "" {
		cleaned := filepath.Clean(customDest)
		if cleaned == "" || cleaned == "." || strings.ContainsRune(cleaned, 0) {
			return nil, fmt.Errorf("%w: invalid custom destination path", ErrInvalidDestination)
		}

		if filepath.IsAbs(cleaned) {
			resolvedDest = cleaned
		} else {
			// Relative custom dest resolved under effectiveDefaultDir
			relResolved := filepath.Join(effectiveDefaultDir, cleaned)
			rel, err := filepath.Rel(effectiveDefaultDir, relResolved)
			if err != nil || strings.HasPrefix(rel, "..") {
				return nil, fmt.Errorf("%w: relative destination path escapes base directory", ErrInvalidDestination)
			}
			resolvedDest = relResolved
		}
	} else if categoryID != "" {
		cat, err := s.categoryRepo.GetByID(ctx, categoryID)
		if err != nil {
			return nil, fmt.Errorf("get category failed: %w", err)
		}
		if cat == nil {
			return nil, fmt.Errorf("%w: category %s not found", ErrCategoryNotFound, categoryID)
		}
		resolvedCategoryID = cat.ID
		catDir := strings.TrimSpace(cat.Directory)
		cleaned := filepath.Clean(catDir)

		if filepath.IsAbs(cleaned) {
			resolvedDest = cleaned
		} else {
			relResolved := filepath.Join(effectiveDefaultDir, cleaned)
			rel, err := filepath.Rel(effectiveDefaultDir, relResolved)
			if err != nil || strings.HasPrefix(rel, "..") {
				return nil, fmt.Errorf("%w: category directory path escapes base directory", ErrInvalidDestination)
			}
			resolvedDest = relResolved
		}
	}

	resolvedPolicy := policy
	if resolvedPolicy == "" {
		resolvedPolicy = defaultPolicy
	}
	if !ValidConflictPolicy(resolvedPolicy) {
		return nil, fmt.Errorf("%w: invalid conflict policy %s", ErrInvalidDestination, resolvedPolicy)
	}

	// A Job-owned work directory keyed by the Job ID: engine partial state written there can only ever be adopted by
	// the same Job (D-6), never by another Job whose output has the same file name.
	resolvedWorkDir := ""
	if needsWorkDir {
		resolvedWorkDir = s.stagingDirIn(resolvedDest, effectiveTempDir, jobID)
		if resolvedWorkDir == "" {
			resolvedWorkDir = filepath.Join(effectiveTempDir, jobID)
		}
	}

	return &StorageResolution{
		CategoryID:     resolvedCategoryID,
		DestinationDir: resolvedDest,
		WorkDir:        resolvedWorkDir,
		ConflictPolicy: resolvedPolicy,
	}, nil
}

// PrepareWorkDir creates the job's temporary work directory and writes the safety marker.
func (s *StorageService) PrepareWorkDir(ctx context.Context, jobID, workDir string) error {
	if workDir == "" {
		return nil
	}
	s.stagingMu.Lock()
	defer s.stagingMu.Unlock()
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return unusableFolder("create work directory", workDir, err)
	}
	if err := WriteWorkDirMarker(workDir, jobID); err != nil {
		return err
	}
	if IsNextToDownloads(workDir) {
		parent := filepath.Dir(filepath.Clean(workDir))
		if err := hide(parent); err != nil {
			log.Printf("PrepareWorkDir: %s stays visible: %v", parent, err)
		}
	}
	return nil
}

// Preflight checks that destinationDir and workDir have sufficient free space before engine execution.
func (s *StorageService) Preflight(ctx context.Context, destinationDir, workDir string, totalBytes, completedBytes int64) error {
	_, _, minFreeSpace, _ := s.getEffectiveDefaults(ctx)

	var remainingBytes int64
	if totalBytes > 0 {
		rem := totalBytes - completedBytes
		if rem > 0 {
			remainingBytes = rem
		}
	}

	// Verify & create destination directory if needed
	if err := os.MkdirAll(destinationDir, 0755); err != nil {
		return unusableFolder("create destination directory", destinationDir, err)
	}
	if err := s.checkFree(destinationDir, remainingBytes, minFreeSpace); err != nil {
		return err
	}

	if workDir != "" {
		if err := os.MkdirAll(workDir, 0755); err != nil {
			return unusableFolder("create work directory", workDir, err)
		}
		return s.checkFree(workDir, remainingBytes, minFreeSpace)
	}

	return nil
}

// ResolveFinalPath determines the final destination path for a file under policy without moving it. The name stays free
// for the caller only while it holds LockFolder.
func (s *StorageService) ResolveFinalPath(srcPath, destinationDir string, policy FilenameConflictPolicy) (string, error) {
	return ResolveFinalPath(srcPath, destinationDir, policy)
}

// FinalizeFileToPath moves srcPath to exactDestPath without re-resolving or selecting an alternate path.
// If exactDestPath exists and allowOverwrite is false, it returns ErrFileConflict, preserving both source and destination.
func (s *StorageService) FinalizeFileToPath(ctx context.Context, srcPath, exactDestPath string, allowOverwrite bool) error {
	if _, err := os.Stat(srcPath); err != nil {
		return fmt.Errorf("%w: source file %s does not exist: %v", ErrStorageError, srcPath, err)
	}

	destDir := filepath.Dir(exactDestPath)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("%w: failed to create destination directory %s: %w", ErrStorageError, destDir, err)
	}

	if err := MoveOrCopyFileExact(srcPath, exactDestPath, allowOverwrite); err != nil {
		return fmt.Errorf("%w: failed to move file to final destination %s: %w", ErrStorageError, exactDestPath, err)
	}

	return nil
}

// FinalizeFile safely moves a completed file from srcPath to destinationDir according to policy.
func (s *StorageService) FinalizeFile(ctx context.Context, srcPath, destinationDir string, policy FilenameConflictPolicy) (string, error) {
	defer LockFolder(destinationDir)()

	if _, err := os.Stat(srcPath); err != nil {
		return "", fmt.Errorf("%w: source file %s does not exist: %v", ErrStorageError, srcPath, err)
	}

	if err := os.MkdirAll(destinationDir, 0755); err != nil {
		return "", fmt.Errorf("%w: failed to create destination directory %s: %w", ErrStorageError, destinationDir, err)
	}

	finalPath, err := ResolveFinalPath(srcPath, destinationDir, policy)
	if err != nil {
		return "", err
	}

	allowOverwrite := (policy == ConflictPolicyOverwrite)
	if err := MoveOrCopyFileExact(srcPath, finalPath, allowOverwrite); err != nil {
		return "", fmt.Errorf("%w: failed to move file to final destination %s: %w", ErrStorageError, finalPath, err)
	}

	return finalPath, nil
}

// CleanupWorkDir removes jobID's temporary work directory after validating the safety marker.
// If the directory is already absent, it returns nil (idempotent success).
// If the directory exists, it requires a valid safety marker before removal.
func (s *StorageService) CleanupWorkDir(ctx context.Context, jobID, workDir string) error {
	if workDir == "" {
		return nil
	}
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()

	fi, err := os.Stat(workDir)
	if errors.Is(err, os.ErrNotExist) {
		s.removeEmptyStagingFolder(workDir)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: failed to stat work directory %s: %v", ErrStorageError, workDir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: work directory %s is not a directory", ErrStorageError, workDir)
	}

	if err := ValidateWorkDirMarker(workDir, jobID); err != nil {
		return fmt.Errorf("refusing workdir cleanup for job %s: %w", jobID, err)
	}

	// The marker goes last: without it, a folder that could not be deleted completely would stay for ever.
	if err := EmptyWorkDir(workDir, jobID); err != nil {
		return err
	}
	if err := removeAllFunc(workDir); err != nil {
		// A download that is being stopped can have added a file since then.
		if _, statErr := os.Stat(workDir); statErr == nil {
			err = errors.Join(err, os.WriteFile(filepath.Join(workDir, WorkDirMarkerFilename), []byte(jobID+"\n"), 0o644))
		}
		return err
	}
	s.removeEmptyStagingFolder(workDir)
	return nil
}

// CleanupStaleWorkDirs removes orphaned work directories in tempDir whose job is inactive or absent.
func (s *StorageService) CleanupStaleWorkDirs(ctx context.Context, activeJobIDs map[string]bool) error {
	_, tempDir, _, _ := s.getEffectiveDefaults(ctx)

	entries, err := os.ReadDir(tempDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read tempDir: %w", err)
	}

	cleanTempDir := filepath.Clean(tempDir)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		workDir := filepath.Join(tempDir, entry.Name())
		// Ensure workDir is an immediate child directory of tempDir
		if filepath.Dir(filepath.Clean(workDir)) != cleanTempDir {
			continue
		}

		markerPath := filepath.Join(workDir, WorkDirMarkerFilename)
		data, err := os.ReadFile(markerPath)
		if err != nil {
			continue // Not a GoDownloader workdir or missing marker
		}

		jobID := strings.TrimSpace(string(data))
		if jobID == "" {
			continue // Invalid or empty marker
		}

		if !activeJobIDs[jobID] {
			if err := removeAllFunc(workDir); err != nil {
				log.Printf("CleanupStaleWorkDirs: failed to remove stale workdir %s for job %s: %v", workDir, jobID, err)
			}
		}
	}

	return nil
}
