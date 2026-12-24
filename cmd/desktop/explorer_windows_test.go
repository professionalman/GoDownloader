//go:build windows

package main

import "testing"

// Explorer splits its command line at commas, so the whole path must be inside the quotes.
func TestExplorerCommandLine(t *testing.T) {
	if got := explorerCommandLine(`D:\My files, 2026\a b.pdf`, true); got != `explorer.exe /select,"D:\My files, 2026\a b.pdf"` {
		t.Fatal(got)
	}
	if got := explorerCommandLine(`D:\My files, 2026`, false); got != `explorer.exe "D:\My files, 2026"` {
		t.Fatal(got)
	}
}
