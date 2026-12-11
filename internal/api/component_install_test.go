package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"downloader/internal/toolmanager"
)

type componentTools struct {
	ManagedToolService
	err  error
	last string
}

func (c *componentTools) InstallComponent(_ context.Context, name string) (toolmanager.ComponentResult, error) {
	c.last = name
	return toolmanager.ComponentResult{Component: name, Version: "2.9.9", Changed: true, RestartRequired: true}, c.err
}

func installReq(h *Handler, name string) *httptest.ResponseRecorder {
	r := mux.SetURLVars(httptest.NewRequest(http.MethodPost, "/api/v1/tools/components/"+name+"/install", nil), map[string]string{"name": name})
	w := httptest.NewRecorder()
	h.InstallComponentTool(w, r)
	return w
}

func TestInstallComponentTool(t *testing.T) {
	h := &Handler{}
	if w := installReq(h, "deno"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no tools: %d", w.Code)
	}
	tools := &componentTools{}
	h.SetManagedToolService(tools)
	w := installReq(h, "deno")
	if w.Code != http.StatusOK || tools.last != "deno" || !strings.Contains(w.Body.String(), `"restartRequired":true`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if w := installReq(h, "curl"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown component: %d", w.Code)
	}
	tools.err = errors.New("boom")
	if w := installReq(h, "ffmpeg"); w.Code < 400 {
		t.Fatalf("failure not reported: %d", w.Code)
	}
	h.SetManagedToolService(struct{ ManagedToolService }{})
	if w := installReq(h, "ffmpeg"); w.Code != http.StatusNotFound {
		t.Fatalf("service without component support: %d", w.Code)
	}
}
