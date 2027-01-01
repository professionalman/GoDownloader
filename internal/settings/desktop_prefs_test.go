package settings

import (
	"context"
	"testing"
)

// Both are on until they are switched off.
func TestKeepAwakeAndNotifications(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	for name, pref := range map[string]struct {
		get func(context.Context) (bool, error)
		set func(context.Context, bool) error
	}{"keep awake": {e.svc.KeepAwake, e.svc.SetKeepAwake}, "notifications": {e.svc.Notifications, e.svc.SetNotifications}} {
		for _, want := range []bool{true, false, true} {
			if got, err := pref.get(ctx); err != nil || got != want {
				t.Fatalf("%s: %v, %v; want %v", name, got, err, want)
			}
			if err := pref.set(ctx, !want); err != nil {
				t.Fatal(err)
			}
		}
	}
}
