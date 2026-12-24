//go:build !windows

package main

import (
	"fmt"
	"os"
)

func showErrorMessage(title, text string) {
	fmt.Fprintf(os.Stderr, "%s\n%s\n", title, text)
}

func showInfoMessage(title, text string) {
	fmt.Fprintf(os.Stderr, "%s\n%s\n", title, text)
}

// askYesNo cannot ask here, so the answer is the preselected No.
func askYesNo(title, text string) bool {
	showErrorMessage(title, text)
	return false
}
