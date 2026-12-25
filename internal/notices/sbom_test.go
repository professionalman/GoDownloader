package notices

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// notInTheWindowsProgram are the components of the notices that only the server or a development build contains.
var notInTheWindowsProgram = []string{"github.com/gorilla/mux", "github.com/rs/cors", "github.com/mattn/go-colorable", "github.com/mattn/go-isatty"}

const goInNotices = "The Go programming language (standard library and runtime)"

func windowsSBOM(t *testing.T) ([]byte, bom) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(repoRoot, "web", "node_modules")); err != nil {
		t.Skip("web/node_modules not installed")
	}
	data, err := SBOM(repoRoot, "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	var list bom
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&list); err != nil {
		t.Fatal(err)
	}
	return data, list
}

// The licence notices and the component list describe the same components, versions and licences.
func TestSBOMAndNoticesNameTheSameComponents(t *testing.T) {
	_, list := windowsSBOM(t)
	text, err := os.ReadFile(filepath.Join(repoRoot, "THIRD_PARTY_NOTICES.md"))
	if err != nil {
		t.Fatal(err)
	}
	var noticed, listed []string
	for _, row := range regexp.MustCompile(`(?m)^\| (\S.*?) \| (\S*) \| (\S.*?) \|\r?$`).FindAllStringSubmatch(string(text), -1) {
		switch name := row[1]; {
		case name == "Component" || slices.Contains(notInTheWindowsProgram, name):
		case name == goInNotices:
			noticed = append(noticed, "std "+row[3])
		default:
			noticed = append(noticed, name+" "+row[2]+" "+row[3])
		}
	}
	for _, c := range list.Components {
		entry := c.Name + " " + c.Version + " " + c.Licenses[0].License.ID
		if c.Name == "std" {
			entry = "std " + c.Licenses[0].License.ID // the notices name no Go version
		}
		listed = append(listed, entry)
	}
	slices.Sort(noticed)
	slices.Sort(listed)
	if len(listed) < 10 || !slices.Equal(noticed, listed) {
		t.Fatalf("notices %q\nSBOM    %q", noticed, listed)
	}
}

// The rules of the CycloneDX 1.7 schema for the fields that are used.
func TestSBOMStructure(t *testing.T) {
	data, list := windowsSBOM(t)
	if again, _ := SBOM(repoRoot, "1.2.3"); !bytes.Equal(data, again) {
		t.Error("the same sources gave another list")
	}
	if bytes.Contains(data, []byte("timestamp")) {
		t.Error("the list contains a time")
	}
	if list.BOMFormat != "CycloneDX" || list.SpecVersion != "1.7" || list.Version != 1 ||
		!regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`).MatchString(list.SerialNumber) {
		t.Errorf("header %s %s %d %s", list.BOMFormat, list.SpecVersion, list.Version, list.SerialNumber)
	}
	if p := list.Metadata.Component; p.Type != "application" || p.Name != "GoDownloader" || p.Version != "1.2.3" {
		t.Errorf("program %+v", p)
	}
	digits := map[string]int{"SHA-256": 64, "SHA-512": 128}
	purl := regexp.MustCompile(`^pkg:(golang/[a-z0-9./_\-]+|npm/(%40[a-z0-9\-]+/)?[a-z0-9.\-]+)@v?\d[0-9A-Za-z.\-]*$`)
	var refs []string
	for _, c := range list.Components {
		if c.Type != "library" || !purl.MatchString(c.PURL) || !strings.HasSuffix(c.PURL, "@"+c.Version) || slices.Contains(refs, c.Ref) {
			t.Errorf("component %+v", c)
		}
		refs = append(refs, c.Ref)
		if len(c.Hashes) == 0 && c.Name != "std" {
			t.Errorf("%s has no hash", c.Name)
		}
		for _, h := range c.Hashes {
			if len(h.Content) != digits[h.Algorithm] || !regexp.MustCompile(`^[0-9a-f]+$`).MatchString(h.Content) {
				t.Errorf("%s has the hash %+v", c.Name, h)
			}
		}
	}
	if len(list.Dependencies) != 1 || list.Dependencies[0].Ref != list.Metadata.Component.Ref || !slices.Equal(list.Dependencies[0].DependsOn, refs) {
		t.Errorf("dependencies %+v", list.Dependencies)
	}
}
