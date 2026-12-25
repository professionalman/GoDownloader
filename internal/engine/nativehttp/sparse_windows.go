package nativehttp

import (
	"os"

	"downloader/internal/osfile"
)

// unwrittenAllocation is the disk space path already holds beyond its written bytes: versions up to 0.9.2 reserved the
// full size of a multi-connection download, so that space must not be asked for a second time.
func unwrittenAllocation(path string, written int64) int64 {
	if osfile.IsSparse(path) {
		return 0
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return max(0, fi.Size()-written)
}
