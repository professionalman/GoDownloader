package hours

import (
	"testing"
	"time"
)

var everyDay = []int{0, 1, 2, 3, 4, 5, 6}

func at(t *testing.T, text string) time.Time {
	t.Helper()
	// Berlin changes the clock at 2 o'clock on 2027-03-28 (to 3 o'clock) and at 3 o'clock on 2027-10-31 (to 2 o'clock).
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no time zones on this system")
	}
	got, err := time.ParseInLocation("2006-01-02 15:04", text, zone)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestOpen(t *testing.T) {
	night := Hours{true, "23:00", "07:00", everyDay}
	office := Hours{true, "09:00", "17:30", []int{1, 2, 3, 4, 5}}
	fridayNight := Hours{true, "22:00", "08:00", []int{5}}
	wholeDay := Hours{true, "06:00", "06:00", []int{6}}
	for _, c := range []struct {
		name string
		h    Hours
		at   string
		open bool
	}{
		{"before the night", night, "2027-01-04 22:59", false},
		{"the night begins", night, "2027-01-04 23:00", true},
		{"after midnight", night, "2027-01-05 00:10", true},
		{"the last minute", night, "2027-01-05 06:59", true},
		{"the night is over", night, "2027-01-05 07:00", false},
		{"a working day", office, "2027-01-04 09:00", true},
		{"after work", office, "2027-01-04 17:30", false},
		{"Saturday", office, "2027-01-09 12:00", false},
		{"Friday evening", fridayNight, "2027-01-08 22:00", true},
		{"the morning after Friday", fridayNight, "2027-01-09 07:59", true},
		{"Saturday evening", fridayNight, "2027-01-09 22:00", false},
		{"the morning before Friday", fridayNight, "2027-01-08 07:00", false},
		{"a day that begins at 6", wholeDay, "2027-01-09 06:00", true},
		{"Sunday before 6", wholeDay, "2027-01-10 05:59", true},
		{"Sunday at 6", wholeDay, "2027-01-10 06:00", false},
		{"the clock goes forward", night, "2027-03-28 03:30", true},
		{"after the clock went forward", night, "2027-03-28 07:00", false},
		{"after the clock went back", night, "2027-10-31 06:59", true},
		{"switched off", Hours{From: "23:00", To: "07:00", Days: everyDay}, "2027-01-04 12:00", true},
		{"nothing set", Hours{}, "2027-01-04 12:00", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.h.Open(at(t, c.at)); got != c.open {
				t.Errorf("Open = %v, want %v", got, c.open)
			}
		})
	}
}

func TestNext(t *testing.T) {
	for _, c := range []struct {
		name     string
		h        Hours
		at, next string
	}{
		{"this evening", Hours{true, "23:00", "07:00", everyDay}, "2027-01-04 12:00", "2027-01-04 23:00"},
		{"tomorrow, because today has begun", Hours{true, "23:00", "07:00", everyDay}, "2027-01-04 23:00", "2027-01-05 23:00"},
		{"over the weekend", Hours{true, "09:00", "17:30", []int{1, 2, 3, 4, 5}}, "2027-01-08 18:00", "2027-01-11 09:00"},
		{"in a week", Hours{true, "09:00", "10:00", []int{1}}, "2027-01-04 09:00", "2027-01-11 09:00"},
		{"the clock goes forward in between", Hours{true, "09:00", "10:00", []int{0}}, "2027-03-27 20:00", "2027-03-28 09:00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, want := c.h.Next(at(t, c.at)), at(t, c.next); !got.Equal(want) {
				t.Errorf("Next = %v, want %v", got, want)
			}
		})
	}
	if got := Default().Next(at(t, "2027-01-04 12:00")); !got.IsZero() {
		t.Errorf("Next = %v although every time is allowed", got)
	}
}

func TestString(t *testing.T) {
	if got := Default().String(); got != "always" {
		t.Errorf("switched off: %q", got)
	}
	if got := (Hours{true, "23:00", "07:00", []int{5, 6}}).String(); got != "23:00-07:00 from Fri Sat" {
		t.Errorf("%q", got)
	}
}

func TestValidate(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Error(err)
	}
	for name, h := range map[string]Hours{
		"no times":      {Days: everyDay},
		"not a time":    {From: "23:00", To: "24:00", Days: everyDay},
		"no days":       {From: "23:00", To: "07:00"},
		"a wrong day":   {From: "23:00", To: "07:00", Days: []int{7}},
		"the same days": {From: "23:00", To: "07:00", Days: []int{1, 1}},
	} {
		if h.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Whatever is stored, nothing waits forever because of times that cannot be read.
	broken := Hours{Enabled: true, From: "x", To: "y", Days: everyDay}
	if next := broken.Next(at(t, "2027-01-04 12:00")); !next.IsZero() {
		t.Errorf("Next = %v", next)
	}
}
