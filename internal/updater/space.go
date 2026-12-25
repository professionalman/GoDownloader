package updater

import (
	"log"
	"os"
	"path/filepath"

	"downloader/internal/storage"
)

// spaceReserve stays free on every drive that takes part in an update. It also covers the few small files that the setup
// unpacks into the temporary folder, and the uninstaller and shortcut that it writes.
const spaceReserve = 50 << 20

// checkSpace fails with a *storage.SpaceError when a drive has too little room for the rest of the update to av.
func (s *Service) checkSpace(av *Available, target string) error {
	program := fileSize(target)
	installer := av.Manifest.Installer
	// The copy of the program that runs as the helper, and the backup.
	updates := 2 * program
	if fileSize(filepath.Join(s.stateDir, av.Manifest.Version, installer.Name)) != installer.Size {
		updates += installer.Size
	}
	// The new program is unpacked next to the installed one. The signed manifest does not tell its size; the installer
	// compresses it to about two fifths.
	unpacked := max(program, 3*installer.Size)

	needs := []struct {
		dir   string
		bytes int64
	}{{s.stateDir, updates}, {filepath.Dir(target), unpacked}, {os.TempDir(), 0}}
	drives := map[string]*storage.SpaceError{}
	var inOrder []*storage.SpaceError
	for _, need := range needs {
		drive, free, err := s.freeOnDrive(need.dir)
		if err != nil {
			// Not knowing is no reason to refuse: a full drive ends in an error or in the previous version.
			log.Printf("update: free space not known: %v", err)
			continue
		}
		total := drives[drive]
		if total == nil {
			total = &storage.SpaceError{Dir: need.dir, NeededBytes: spaceReserve, FreeBytes: free}
			drives[drive] = total
			inOrder = append(inOrder, total)
		}
		total.NeededBytes += need.bytes
	}
	for _, total := range inOrder {
		if total.FreeBytes < total.NeededBytes {
			return total
		}
	}
	return nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
