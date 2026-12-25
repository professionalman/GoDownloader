package main

import "testing"

func TestWorseThan(t *testing.T) {
	tests := []struct {
		name   string
		now    value
		before float64
		want   bool
	}{
		{"slower start", value{Value: 900, slack: 200}, 400, true},
		{"normal variation", value{Value: 550, slack: 200}, 400, false},
		{"three times as long, but tiny", value{Value: 3, slack: 20}, 1, false},
		{"faster start", value{Value: 100, slack: 200}, 400, false},
		{"lower speed", value{Value: 200, higher: true}, 400, true},
		{"slightly lower speed", value{Value: 300, higher: true}, 400, false},
		{"higher speed", value{Value: 900, higher: true}, 400, false},
		{"not measured before", value{Value: 900}, 0, false},
		{"not measured now", value{Value: 0, higher: true}, 400, false},
	}
	for _, tt := range tests {
		if got := tt.now.worseThan(tt.before); got != tt.want {
			t.Errorf("%s: got %v", tt.name, got)
		}
	}
}

func TestRepeatedReadsAcrossTheBlockEnd(t *testing.T) {
	got := make([]byte, 7)
	if n, err := repeated("abc").ReadAt(got, 2); n != 7 || err != nil || string(got) != "cabcabc" {
		t.Fatalf("got %q, %d, %v", got, n, err)
	}
}
