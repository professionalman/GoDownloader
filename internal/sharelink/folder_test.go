package sharelink

import (
	"context"
	"errors"
	"fmt"
	"html"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func id(name string) string { return name + strings.Repeat("x", 30-len(name)) }

func entry(address, name string) string {
	return fmt.Sprintf(`<div class="flip-entry" id="entry-1" tabindex="0" role="link"><div class="flip-entry-info"><a href="%s" target="_blank">`+
		`<div class="flip-entry-visual"></div><div class="flip-entry-title">%s</div></a></div></div>`, html.EscapeString(address), html.EscapeString(name))
}

func list(name string, entries ...string) string {
	return "<!DOCTYPE html><html><head><title>" + html.EscapeString(name) + `</title></head><body><div class="flip-entries">` + strings.Join(entries, "") + "</div></body></html>"
}

func folderLink(name string) string { return "https://drive.google.com/drive/folders/" + id(name) }
func fileURL(name string) string    { return "https://drive.google.com/file/d/" + id(name) + "/view" }

type pages map[string]string

func (p pages) load(_ context.Context, address string) (string, error) {
	page, ok := p[strings.TrimPrefix(address, "https://drive.google.com/embeddedfolderview?id=")]
	if !ok {
		return "", errors.New("no such page: " + address)
	}
	return page, nil
}

func TestReadFolder(t *testing.T) {
	p := pages{
		id("root"): list(`Course: "A&B"`,
			entry(folderLink("week1"), "Week 1"),
			entry(fileURL("intro")+"?usp=drive_web&resourcekey=0-Ab", "Intro & more.mp4"),
			entry("https://docs.google.com/document/d/"+id("doc")+"/edit?usp=drive_web", "Notes"),
			entry("https://docs.google.com/document/d/"+id("office")+"/edit?usp=drive_web&rtpof=true&sd=true", "1/2 Office.docx"),
			entry(folderLink("private"), "Private")),
		id("week1"): list("Week 1", entry(fileURL("a"), `..\a.mp4`), entry(folderLink("deep"), "../.."), entry(folderLink("root"), "back up")),
		id("deep"):  list("deep", entry(fileURL("b"), "b.mp4")),
	}
	got, err := ReadFolder(context.Background(), folderLink("root")+"?usp=sharing", p.load)
	if err != nil {
		t.Fatal(err)
	}
	const root = "Course_ _A&B_"
	want := &Folder{Name: root, Documents: 1, Unread: 1, Files: []File{
		{Name: "Intro & more.mp4", Folder: root, Source: fileURL("intro") + "?resourcekey=0-Ab"},
		{Name: "1_2 Office.docx", Folder: root, Source: fileURL("office")},
		{Name: ".._a.mp4", Folder: root + "/Week 1", Source: fileURL("a")},
		{Name: "b.mp4", Folder: root + "/Week 1/.._", Source: fileURL("b")},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	for _, f := range got.Files {
		if !IsDriveFile(f.Source) {
			t.Errorf("%s cannot be downloaded", f.Source)
		}
	}
}

func TestReadFolderRefusesOtherPages(t *testing.T) {
	broken := list("x", `<div class="flip-entry"><a href="https://drive.google.com/file/d/1">new design</a></div>`)
	for name, page := range map[string]string{"sign-in": "<html><title>Sign in</title></html>", "changed": broken, "empty": ""} {
		if _, err := ReadFolder(context.Background(), folderLink("root"), pages{id("root"): page}.load); !errors.Is(err, ErrFolderPage) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ReadFolder(context.Background(), fileURL("a"), pages{}.load); !errors.Is(err, ErrFolderPage) {
		t.Errorf("a file: %v", err)
	}
	if got, err := ReadFolder(context.Background(), folderLink("root"), pages{id("root"): list("")}.load); err != nil || got.Files == nil || len(got.Files) != 0 || got.Name == "" {
		t.Errorf("an empty folder: %+v, %v", got, err)
	}
}

func TestReadFolderHasLimits(t *testing.T) {
	// Every folder contains two new ones: without a limit this never ends.
	var mu sync.Mutex
	loaded := 0
	got, err := ReadFolder(context.Background(), folderLink("n"), func(_ context.Context, _ string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		loaded++
		return list("n", entry(folderLink(fmt.Sprintf("l%d-", loaded)), "l"), entry(folderLink(fmt.Sprintf("r%d-", loaded)), "r"), entry(fileURL(fmt.Sprintf("f%d-", loaded)), "f")), nil
	})
	if err != nil || !got.Truncated || loaded > maxSubfolders+1 || len(got.Files) != loaded {
		t.Fatalf("%v, truncated %v, %d pages, %d files", err, got.Truncated, loaded, len(got.Files))
	}
	many := make([]string, maxFolderFiles+1)
	for i := range many {
		many[i] = entry(fileURL(fmt.Sprintf("f%d-", i)), "f")
	}
	got, err = ReadFolder(context.Background(), folderLink("n"), pages{id("n"): list("n", many...)}.load)
	if err != nil || !got.Truncated || len(got.Files) != maxFolderFiles {
		t.Fatalf("%v, truncated %v, %d files", err, got.Truncated, len(got.Files))
	}
}

func TestIsDriveFolder(t *testing.T) {
	for source, want := range map[string]bool{
		folderLink("a"): true, folderLink("a") + "?usp=drive_link": true,
		"https://drive.google.com/drive/u/1/folders/" + id("a"):         true,
		"https://drive.google.com/drive/mobile/folders/" + id("a"):      true,
		"https://drive.google.com/folderview?id=" + id("a"):             true,
		"https://drive.google.com/embeddedfolderview?id=" + id("a"):     true,
		"https://drive.google.com/drive/folders/short":                  false,
		"https://drive.google.com/drive/folders":                        false,
		"https://example.com/drive/folders/" + id("a"):                  false,
		"https://drive.google.com.example.com/drive/folders/" + id("a"): false,
		fileURL("a"): false, "https://drive.google.com/drive/my-drive": false, "": false,
	} {
		if IsDriveFolder(source) != want {
			t.Errorf("%s: %v", source, !want)
		}
	}
}
