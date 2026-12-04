// Command notices regenerates THIRD_PARTY_NOTICES.md (repository root) and the copy shown in the app
// (web/src/generated/third-party-notices.md). Run from the repository root after changing dependencies:
//
//	go run ./tools/notices
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"downloader/internal/notices"
)

// Outputs are the files the notices are written to, relative to the repository root.
var Outputs = []string{"THIRD_PARTY_NOTICES.md", filepath.Join("web", "src", "generated", "third-party-notices.md")}

func main() {
	text, err := notices.Generate(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
	for _, out := range Outputs {
		if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "notices:", err)
			os.Exit(1)
		}
		fmt.Println("wrote", out)
	}
}
