package nativehttp

import (
	"net/http"
	"testing"

	"downloader/internal/job"
)

func TestGoogleDriveLink(t *testing.T) {
	const id = "1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO"
	tr := newTransfer(&job.Job{Source: "https://drive.google.com/file/d/" + id + "/view?usp=sharing"}, t.TempDir())
	if want := "https://drive.usercontent.google.com/download?id=" + id + "&export=download&confirm=t"; tr.source != want {
		t.Fatalf("loads %s", tr.source)
	}
	// A sign-in page or a notice of Google is no file, but a shared web page is one.
	const page = "text/html; charset=utf-8"
	header := http.Header{"Content-Type": {page}}
	for _, started := range []string{"", "video.mp4", "notes.html"} {
		if !unexpectedPage(page, header, tr.source, started) {
			t.Errorf("a page is saved as the file (%q)", started)
		}
	}
	if pageError(tr.source) != errDrivePage || pageError("https://example.com/a.zip") != errWebPage {
		t.Error("the wrong explanation")
	}
	header.Set("Content-Disposition", `attachment; filename="shared.html"`)
	if unexpectedPage(page, header, tr.source, "") {
		t.Error("a shared web page is refused")
	}
}
