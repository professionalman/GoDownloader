// Package sqlitex belongs to the replacement described in package sqlite.
package sqlitex

import (
	"errors"

	sqlite "github.com/go-llsqlite/adapter"
)

var errLeftOut = errors.New("the SQLite database of the torrent library is not part of GoDownloader")

func Exec(*sqlite.Conn, string, func(*sqlite.Stmt) error, ...any) error { return errLeftOut }

func ExecScript(*sqlite.Conn, string) error { return errLeftOut }
