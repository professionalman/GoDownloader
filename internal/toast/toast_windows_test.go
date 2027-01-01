package toast

import (
	"runtime"
	"testing"
	"time"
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

// Nothing is shown, and no notification belongs to this sender.
func TestClear(t *testing.T) {
	n := &Notifier{app: App{ID: "GoDownloader.Test"}, jobs: make(chan job)}
	if err := n.Clear(10 * time.Millisecond); err == nil {
		t.Error("Clear did not stop waiting")
	}
	ready := make(chan error)
	go n.run(ready)
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	if err := n.Clear(30 * time.Second); err != nil {
		t.Error(err)
	}
	n.app.ID = ""
	if err := n.Clear(30 * time.Second); err == nil {
		t.Error("Windows did not get the ID of the sender")
	}
}
