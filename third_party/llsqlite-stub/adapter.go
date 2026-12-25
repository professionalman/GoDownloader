// Package sqlite takes the place of github.com/go-llsqlite/adapter (see "replace" in the go.mod of GoDownloader).
//
// The torrent library uses that module only for its own database of finished pieces. GoDownloader keeps this information
// itself. The real module contains a second copy of SQLite, which cannot be linked together with the one GoDownloader uses
// for its database. This one has just enough for the library to compile, and never opens a database.
package sqlite

import "errors"

var errLeftOut = errors.New("the SQLite database of the torrent library is not part of GoDownloader")

type Conn struct{}

type Stmt struct{}

func OpenConn(string, int) (*Conn, error) { return nil, errLeftOut }

func (*Conn) Close() error { return nil }

func (*Stmt) ColumnInt(int) int { return 0 }
