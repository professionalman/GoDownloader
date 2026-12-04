package settings

import (
	"context"
	"encoding/json"
	"testing"
)

func TestDirectEngineSettingPersistsAndValidates(t *testing.T) {
	e := newCovEnv(t, false)
	ctx := context.Background()
	st, err := e.svc.GetSettings(ctx)
	if err != nil || st.Network.DirectEngine != "" {
		t.Fatalf("default %q %v", st.Network.DirectEngine, err)
	}
	update := func(body string) (*AppSettings, error) {
		var req UpdateSettingsRequest
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.ValidateUpdate(ctx, &req); err != nil {
			return nil, err
		}
		return e.svc.UpdatePowerSettings(ctx, &req)
	}
	if _, err := update(`{"network":{"directEngine":"native_http"}}`); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.svc.GetSettings(ctx); st.Network.DirectEngine != "native_http" {
		t.Fatalf("not persisted: %q", st.Network.DirectEngine)
	}
	// Other network edits keep the choice.
	if _, err := update(`{"network":{"userAgent":"UA"}}`); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.svc.GetSettings(ctx); st.Network.DirectEngine != "native_http" || st.Network.UserAgent != "UA" {
		t.Fatalf("choice lost: %+v", st.Network)
	}
	if _, err := update(`{"network":{"directEngine":"wget"}}`); err == nil {
		t.Fatal("invalid engine accepted by ValidateUpdate")
	}
	var bad UpdateSettingsRequest
	_ = json.Unmarshal([]byte(`{"network":{"directEngine":"curl"}}`), &bad)
	if _, err := e.svc.UpdatePowerSettings(ctx, &bad); err == nil {
		t.Fatal("invalid engine accepted by UpdatePowerSettings")
	}
	if _, err := update(`{"network":{"directEngine":""}}`); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.svc.GetSettings(ctx); st.Network.DirectEngine != "" {
		t.Fatalf("reset failed: %q", st.Network.DirectEngine)
	}
}
