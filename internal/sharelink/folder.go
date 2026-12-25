package sharelink

import (
	"context"
	"errors"
	"html"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"downloader/internal/filename"
)

const (
	maxFolderFiles = 5000
	maxSubfolders  = 500
	maxFolderDepth = 15
	folderReaders  = 6 // pages that are loaded at the same time
)

// ErrFolderPage means that Google sent another page than the list of a folder, for example the form for signing in.
var ErrFolderPage = errors.New("not the list of a folder")

// Folder is what a shared folder on Google Drive contains, with all folders in it.
type Folder struct {
	Name  string `json:"name"`
	Files []File `json:"files"`
	// Documents counts Google documents. They are no files and cannot be downloaded.
	Documents int `json:"documents"`
	// Unread counts folders in the folder whose content is not known.
	Unread int `json:"unread"`
	// Truncated means that there are more files or folders than GoDownloader lists.
	Truncated bool `json:"truncated"`
}

// File is a file in a shared folder.
type File struct {
	Name string `json:"name"`
	// Folder is the path of the folders it lies in, beginning with the shared one and divided by "/".
	Folder string `json:"folder"`
	Source string `json:"source"`
}

// IsDriveFolder reports whether source leads to a folder on Google Drive.
func IsDriveFolder(source string) bool { return folderPage(source) != "" }

// folderPage returns the address of the simple list that Google offers for a folder, for use in other web pages.
func folderPage(source string) string {
	u, parts := parse(source)
	if u == nil || u.Hostname() != "drive.google.com" {
		return ""
	}
	id := ""
	switch n := len(parts); {
	case n > 1 && parts[n-2] == "folders":
		id = parts[n-1]
	case n == 1 && (parts[0] == "folderview" || parts[0] == "embeddedfolderview"):
		id = u.Query().Get("id")
	}
	if !driveIDRe.MatchString(id) {
		return ""
	}
	return "https://drive.google.com/embeddedfolderview?id=" + id + resourceKey(u)
}

// resourceKey returns the key that some files and folders shared before 2021 need, as a part of an address.
func resourceKey(u *url.URL) string {
	if key := u.Query().Get("resourcekey"); key != "" {
		return "&resourcekey=" + url.QueryEscape(key)
	}
	return ""
}

// node is one folder while the lists are read.
type node struct {
	page    string
	path    string
	files   []File
	folders []*node
	err     error
}

// ReadFolder lists the files of a shared folder. load returns the web page of an address.
func ReadFolder(ctx context.Context, source string, load func(ctx context.Context, address string) (string, error)) (*Folder, error) {
	page := folderPage(source)
	if page == "" {
		return nil, ErrFolderPage
	}
	result := &Folder{Files: []File{}}
	root := &node{page: page}
	known := map[string]bool{page: true} // a folder can contain a link to a folder above it
	files, folders := 0, 0
	level := []*node{root}
	for depth := 0; len(level) > 0; depth++ {
		pages := make([]string, len(level))
		var wg sync.WaitGroup
		slots := make(chan struct{}, folderReaders)
		for i, n := range level {
			wg.Add(1)
			go func() {
				defer wg.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				pages[i], n.err = load(ctx, n.page)
			}()
		}
		wg.Wait()

		var next []*node
		for i, n := range level {
			var list *folderList
			if n.err == nil {
				list, n.err = parseFolder(pages[i])
			}
			if n.err != nil {
				if n == root {
					return nil, n.err
				}
				result.Unread++
				continue
			}
			if n == root {
				result.Name = filename.SafeFolder(list.name)
				if result.Name == "" {
					result.Name = "Google Drive folder"
				}
				n.path = result.Name
			}
			result.Documents += list.documents
			for _, f := range list.files {
				if files++; files > maxFolderFiles {
					result.Truncated = true
					break
				}
				f.Folder = n.path
				n.files = append(n.files, f)
			}
			for _, sub := range list.folders {
				if known[sub.page] {
					continue
				}
				known[sub.page] = true
				if folders++; folders > maxSubfolders || depth >= maxFolderDepth {
					result.Truncated = true
					break
				}
				sub.path = n.path + "/" + sub.path
				n.folders = append(n.folders, sub)
				next = append(next, sub)
			}
		}
		level = next
	}
	root.collect(result)
	return result, nil
}

func (n *node) collect(result *Folder) {
	result.Files = append(result.Files, n.files...)
	for _, sub := range n.folders {
		sub.collect(result)
	}
}

type folderList struct {
	name      string
	files     []File
	folders   []*node // path holds the name only
	documents int
}

var (
	pageTitleRe  = regexp.MustCompile(`(?s)<title>(.*?)</title>`)
	entryLinkRe  = regexp.MustCompile(`<a\s[^>]*href="([^"]*)"`)
	entryTitleRe = regexp.MustCompile(`(?s)class="flip-entry-title"[^>]*>(.*?)</div>`)
)

// parseFolder reads the list of one folder.
func parseFolder(page string) (*folderList, error) {
	_, entries, ok := strings.Cut(page, `class="flip-entries"`)
	title := pageTitleRe.FindStringSubmatch(page)
	if !ok || title == nil {
		return nil, ErrFolderPage
	}
	list := &folderList{name: html.UnescapeString(title[1])}
	for _, entry := range strings.Split(entries, `class="flip-entry"`)[1:] {
		link, name := entryLinkRe.FindStringSubmatch(entry), entryTitleRe.FindStringSubmatch(entry)
		if link == nil || name == nil {
			return nil, ErrFolderPage // Google has changed the page: an incomplete list would look like a complete one
		}
		address, label := html.UnescapeString(link[1]), html.UnescapeString(name[1])
		if sub := folderPage(address); sub != "" {
			label = filename.SafeFolder(label)
			if label == "" {
				label = "Folder"
			}
			list.folders = append(list.folders, &node{page: sub, path: label})
			continue
		}
		file := fileLink(address)
		if file == "" {
			list.documents++
			continue
		}
		label = filename.Safe(strings.NewReplacer("/", "_", "\\", "_").Replace(label))
		if label == "" {
			label = "Google Drive file"
		}
		list.files = append(list.files, File{Name: label, Source: file})
	}
	return list, nil
}

// fileLink returns the share link of the file behind an entry of a folder, or "" for a Google document.
func fileLink(address string) string {
	u, id := driveFile(address)
	if id == "" {
		var parts []string
		// An Office file opens in Google's editors as well, but it is a file.
		if u, parts = parse(address); u != nil && u.Hostname() == "docs.google.com" && u.Query().Get("rtpof") == "true" &&
			len(parts) > 2 && parts[1] == "d" && driveIDRe.MatchString(parts[2]) {
			id = parts[2]
		}
	}
	if id == "" {
		return ""
	}
	link := "https://drive.google.com/file/d/" + id + "/view"
	if key := resourceKey(u); key != "" {
		link += "?" + key[1:]
	}
	return link
}
