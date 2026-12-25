package main

import "testing"

func TestWindowSizeFitsTheScreen(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		workWidth, workHeight int
		wantWidth, wantHeight int
	}{
		{"large screen", 1920, 1040, 1200, 800},
		{"small laptop", 1366, 728, 1200, 728},
		{"full HD at 175 %", 1097, 589, 1097, 589},
		{"not known", 0, 0, 1200, 800},
	} {
		if w, h := windowSize(tc.workWidth, tc.workHeight); w != tc.wantWidth || h != tc.wantHeight {
			t.Errorf("%s: %d x %d, want %d x %d", tc.name, w, h, tc.wantWidth, tc.wantHeight)
		}
	}
}
