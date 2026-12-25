// Command sbom writes the component list (CycloneDX) of the Windows program to standard output. `tools/release package`
// adds the same list to a release. Run from the repository root:
//
//	go run ./tools/sbom > sbom.cdx.json
package main

import (
	"fmt"
	"os"

	"downloader/internal/notices"
	"downloader/internal/releasever"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "sbom:", err)
		os.Exit(1)
	}
}

func run() error {
	release, err := releasever.Current(".")
	if err != nil {
		return err
	}
	list, err := notices.SBOM(".", release.Version)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(list)
	return err
}
