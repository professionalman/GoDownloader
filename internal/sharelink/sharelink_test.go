package sharelink

import "testing"

func TestAddressOfDriveFiles(t *testing.T) {
	const id = "1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO"
	const file = "https://drive.usercontent.google.com/download?id=" + id + "&export=download&confirm=t"
	for source, want := range map[string]string{
		"https://drive.google.com/file/d/" + id + "/view?usp=sharing":                 file,
		"https://drive.google.com/file/d/" + id + "/view?usp=drive_link":              file,
		"https://drive.google.com/file/d/" + id:                                       file,
		"http://DRIVE.google.com/file/d/" + id + "/edit":                              file,
		"https://drive.google.com/file/u/1/d/" + id + "/preview":                      file,
		"https://drive.google.com/u/0/uc?id=" + id + "&export=download":               file,
		"https://drive.google.com/a/example.com/file/d/" + id + "/view":               file,
		"https://drive.google.com/open?id=" + id:                                      file,
		"https://drive.google.com/uc?export=download&id=" + id:                        file,
		"https://docs.google.com/uc?export=download&id=" + id:                         file,
		"https://drive.usercontent.google.com/download?id=" + id + "&export=download": file,
		file: file,
		"https://drive.google.com/file/d/" + id + "/view?resourcekey=0-Ab_c%26x": file + "&resourcekey=0-Ab_c%26x",
	} {
		if got := Address(source); got != want {
			t.Errorf("%s\n got %s\nwant %s", source, got, want)
		}
		if !IsDriveFile(source) || Problem(source) != "" {
			t.Errorf("%s: %v, %q", source, IsDriveFile(source), Problem(source))
		}
	}
}

func TestOtherLinksStayAsTheyAre(t *testing.T) {
	for _, source := range []string{
		"https://example.com/file/d/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO/view",
		"https://drive.google.com.example.com/uc?id=1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO",
		"https://drive.google.com/",
		"https://drive.google.com/drive/my-drive",
		"https://drive.google.com/file/d/short/view",
		"https://drive.google.com/uc?id=../../etc/passwd",
		"https://docs.google.com/document/d/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO/export?format=pdf",
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		"%zz", "",
	} {
		if got := Address(source); got != source || IsDriveFile(source) || Problem(source) != "" {
			t.Errorf("%q became %q, %q", source, got, Problem(source))
		}
	}
}

func TestLinksWithoutAFile(t *testing.T) {
	const id = "1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO"
	for _, source := range []string{
		"https://drive.google.com/drive/folders/" + id + "?usp=sharing",
		"https://drive.google.com/drive/u/0/folders/" + id,
		"https://drive.google.com/folderview?id=" + id,
		"https://docs.google.com/document/d/" + id + "/edit?usp=sharing",
		"https://docs.google.com/spreadsheets/d/" + id + "/edit#gid=0",
		"https://docs.google.com/presentation/u/0/d/" + id + "/view",
		"https://docs.google.com/document/d/" + id,
	} {
		if Problem(source) == "" || IsDriveFile(source) {
			t.Errorf("%s is taken for a file", source)
		}
	}
}
