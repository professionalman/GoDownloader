package storage

import (
	"errors"
	"os"
	"time"
)

// MarkFromWeb marks a saved download as coming from the internet, like browsers do, so that Windows checks programs before
// they start and Office opens documents in Protected View. Some drives (FAT, some network folders) cannot store it.
func MarkFromWeb(path, source string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path+":Zone.Identifier", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(webMark(source))
	return errors.Join(writeErr, f.Close(), os.Chtimes(path, time.Time{}, fi.ModTime()))
}
