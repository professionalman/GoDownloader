package settings

import (
	"context"
	"testing"
)

func TestKeepAwake(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	for _, want := range []bool{true, false, true} { // on until it is switched off
		if got, err := e.svc.KeepAwake(ctx); err != nil || got != want {
			t.Fatalf("keep awake: %v, %v; want %v", got, err, want)
		}
		if err := e.svc.SetKeepAwake(ctx, !want); err != nil {
			t.Fatal(err)
		}
	}
}
