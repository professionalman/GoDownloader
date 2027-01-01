//go:build !windows

package browserhost

import (
	"context"
	"errors"
	"os"
)

// Server is only available on Windows.
type Server struct{}

func Listen(string, func(context.Context, Request) Response) (*Server, error) {
	return nil, errors.New("the connection to browsers is only available on Windows")
}

func (*Server) Close() {}

func dial(context.Context, string) (*os.File, error) { return nil, errNotRunning }
