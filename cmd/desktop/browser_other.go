//go:build !windows

package main

import "errors"

func startInBackground() (<-chan int, error) {
	return nil, errors.New("GoDownloader is started by browsers only on Windows")
}
