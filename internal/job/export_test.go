package job

import (
	"net/http"
	"net/url"
	"testing"
)

// SetWindowsProxyForTest replaces the proxy that is set in Windows until the test ends.
func SetWindowsProxyForTest(t *testing.T, find func(*http.Request) (*url.URL, error)) {
	before := windowsProxy
	windowsProxy = find
	t.Cleanup(func() { windowsProxy = before })
}

// AddActiveForTest registers a copy of j as an active job, exactly as a successful dispatch does. Engine
// observations (monitor ticks) apply only to active jobs, so external-package tests use this to model a running job.
func (m *Manager) AddActiveForTest(j *Job) {
	c := *j
	m.addActive(&c)
}
