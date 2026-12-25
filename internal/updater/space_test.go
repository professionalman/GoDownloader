package updater

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newSpaceTest returns a service with an available update, a program of 10 MiB and an installer of 4 MiB. drives tells
// the drive and the free space of a folder.
func newSpaceTest(t *testing.T, drives func(dir string) (string, int64)) (*Service, *fakeGitHub) {
	t.Helper()
	pub, priv := testKey(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.9.4", false, release(t, priv, "0.9.4", make([]byte, 4<<20)))
	s := newService(t, g, pub, "0.9.3")
	s.targetExe = filepath.Join(t.TempDir(), "GoDownloader.exe")
	if err := os.WriteFile(s.targetExe, make([]byte, 10<<20), 0o755); err != nil {
		t.Fatal(err)
	}
	s.SelfExe = func() (string, error) { return s.targetExe, nil }
	s.freeOnDrive = func(dir string) (string, int64, error) {
		drive, free := drives(dir)
		return drive, free, nil
	}
	if st := s.Check(context.Background()); st.State != StateAvailable {
		t.Fatalf("%+v", st)
	}
	return s, g
}

func TestUpdateIsNotDownloadedWithoutRoomForAllOfIt(t *testing.T) {
	var free int64
	s, g := newSpaceTest(t, func(string) (string, int64) { return "C:", free })
	// Reserve 50, installer 4, helper and backup 10 each, new program 12.
	free = 86<<20 - 1
	before := g.requestCount()
	st := s.Download(context.Background())
	if st.State != StateAvailable || g.requestCount() != before {
		t.Fatalf("the download was started: %+v", st)
	}
	for _, part := range []string{"The update could not be downloaded. Not enough free space on ", "86.0 MiB needed", "Free some space and try again."} {
		if !strings.Contains(st.Error, part) {
			t.Errorf("%q does not contain %q", st.Error, part)
		}
	}
	free = 86 << 20
	if st := s.Download(context.Background()); st.State != StateReady || st.Error != "" {
		t.Fatalf("%+v", st)
	}
}

// Every drive only has to hold what is written to it, and the space can be gone between download and installation.
func TestUpdateIsNotInstalledWithoutRoomOnEachDrive(t *testing.T) {
	free := map[string]int64{"data": 1 << 30, "program": 1 << 30, "temp": 1 << 30}
	var s *Service
	s, _ = newSpaceTest(t, func(dir string) (string, int64) {
		drive := "temp"
		switch dir {
		case s.stateDir:
			drive = "data"
		case filepath.Dir(s.targetExe):
			drive = "program"
		}
		return drive, free[drive]
	})
	if st := s.Download(context.Background()); st.State != StateReady {
		t.Fatalf("%+v", st)
	}
	started := false
	s.StartHelper = func(string, string) error { started = true; return nil }
	for drive, needed := range map[string]int64{"data": 70, "program": 62, "temp": 50} {
		free[drive] = needed<<20 - 1
		err := s.Install()
		if err == nil || started || !strings.Contains(err.Error(), "MiB needed") {
			t.Fatalf("%s: started=%v, error %v", drive, started, err)
		}
		if st := s.Status(); st.State != StateReady || st.Error != err.Error() {
			t.Fatalf("%s: %+v", drive, st)
		}
		free[drive] = needed << 20 // exactly enough
	}
	if err := s.Install(); err != nil || !started {
		t.Fatalf("started=%v, error %v", started, err)
	}
}
