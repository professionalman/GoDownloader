package toast

import (
	"runtime"
	"testing"
)

// Windows has to understand every name of a file. Nothing is shown.
func TestWindowsReadsTheDocument(t *testing.T) {
	runtime.LockOSThread() // the thread ends with the test
	if err := initialize(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.zip", `<b> & "c".txt`, "дом 家.pdf", "one 😀.bin", "😀😀😀", "𝓼𝓸𝓷𝓰 (official) 🎵.mp4"} {
		text, err := Toast{Title: "Download finished", Text: name, Button: "Show in folder"}.document()
		if err != nil {
			t.Fatal(err)
		}
		document, err := loadDocument(text)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		document.Release()
	}
}
