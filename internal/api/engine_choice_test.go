package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"downloader/internal/database"
	"downloader/internal/engine"
	"downloader/internal/engine/aria2"
	"downloader/internal/engine/nativehttp"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

func TestEngineOfADownload(t *testing.T) {
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"result":"gid"}`)) }))
	defer rpc.Close()
	registry := engine.NewRegistry()
	env := newCovEnv(t, registry)
	registry.Register(nativehttp.EngineName, nativehttp.New(database.NewSQLiteExecutionRepository(env.db)))
	registry.Register("aria2", aria2.NewEngine(rpc.URL, ""))
	registry.SetDirectEngine(nativehttp.EngineName)

	const link = `"source":"http://127.0.0.1:1/f.bin"`
	runRouteCases(t, env, []routeCase{
		{"create with an unknown engine", "POST", "/api/v1/jobs", `{` + link + `,"engine":"wget"}`, 400, job.ErrInvalidRequest},
		{"resolve with an unknown engine", "POST", "/api/v1/capabilities/resolve", `{` + link + `,"engine":"wget"}`, 400, job.ErrInvalidRequest},
	})
	for body, want := range map[string]string{
		`{` + link + `}`:                        nativehttp.EngineName,
		`{` + link + `,"engine":"native_http"}`: nativehttp.EngineName,
		`{` + link + `,"engine":"aria2"}`:       "aria2",
	} {
		rec := env.do(t, "POST", "/api/v1/jobs", body)
		var j job.Job
		_ = json.Unmarshal(rec.Body.Bytes(), &j)
		if rec.Code != 201 || j.Engine != want {
			t.Errorf("%s: status %d, engine %q, want %q", body, rec.Code, j.Engine, want)
		}
	}
	rec := env.do(t, "POST", "/api/v1/jobs/batch", `{"engine":"aria2","inputs":[{`+link+`},{`+link+`,"engine":"native_http"}]}`)
	var batch job.CreateBatchResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &batch)
	if len(batch.Items) != 2 || batch.Items[0].Job.Engine != "aria2" || batch.Items[1].Job.Engine != nativehttp.EngineName {
		t.Errorf("batch: status %d, %s", rec.Code, rec.Body)
	}
	rec = env.do(t, "POST", "/api/v1/capabilities/resolve", `{"source":["http://127.0.0.1:1/f.bin","ftp://127.0.0.1/f.bin"],"engine":"aria2"}`)
	var caps networkpolicy.JobCapabilities
	_ = json.Unmarshal(rec.Body.Bytes(), &caps)
	if caps.DirectLinks != 1 || len(caps.Proxy.SupportedProtocols) != 1 {
		t.Errorf("capabilities: status %d, %+v", rec.Code, caps)
	}
}
