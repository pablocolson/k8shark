package hub

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// runningCaptureServer is a hub whose capture manager sees a running session
// (expiring in an hour, all workers ready) and records PATCHes.
func runningCaptureServer(t *testing.T, idle time.Duration) (*Server, *[]string) {
	t.Helper()
	var patches []string
	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	ds := `{"metadata":{"generation":2,"annotations":{"k8shark.io/capture-state":"running","k8shark.io/capture-expiry":"` + expiry + `"}},` +
		`"spec":{"template":{"spec":{"nodeSelector":{}}}},"status":{"observedGeneration":2,"desiredNumberScheduled":3,"numberReady":3,"currentNumberScheduled":3}}`
	m := &captureManager{api: "https://kube.test", token: "token", namespace: "ns", name: "k8shark-worker", defaultDuration: 15 * time.Minute, maxDuration: time.Hour}
	m.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ds
		if r.Method == http.MethodPatch {
			b, _ := io.ReadAll(r.Body)
			patches = append(patches, string(b))
			body = `{}`
		}
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	s := New(discardLogger(), Options{})
	s.capture = m
	s.idleTimeout = idle
	s.resolver.active = func() bool { return !s.captureStopped.Load() }
	return s, &patches
}

func stoppedPatch(patches []string) bool {
	for _, p := range patches {
		if strings.Contains(p, `"k8shark.io/capture-state":"stopped"`) {
			return true
		}
	}
	return false
}

// A running session nobody watches is stopped after idleTimeout; viewer
// activity, an open dashboard WebSocket, or idleTimeout=0 keep it running.
func TestCaptureIdleStop(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	s, patches := runningCaptureServer(t, 10*time.Minute)
	s.lastViewer.Store(now.Add(-5 * time.Minute).UnixNano())
	s.captureTick(ctx, now)
	if stoppedPatch(*patches) {
		t.Fatal("stopped a session with a viewer 5m ago (idle timeout 10m)")
	}
	if s.captureStopped.Load() {
		t.Error("running session recorded as stopped")
	}

	s.lastViewer.Store(now.Add(-11 * time.Minute).UnixNano())
	s.captureTick(ctx, now)
	if !stoppedPatch(*patches) {
		t.Fatal("idle session (11m, timeout 10m) was not stopped")
	}

	s, patches = runningCaptureServer(t, 10*time.Minute)
	s.lastViewer.Store(now.Add(-time.Hour).UnixNano())
	s.frontCount.Store(1) // a dashboard tab still has the live stream open
	s.captureTick(ctx, now)
	if stoppedPatch(*patches) {
		t.Error("stopped while a dashboard WebSocket is connected")
	}

	s, patches = runningCaptureServer(t, 0)
	s.lastViewer.Store(now.Add(-time.Hour).UnixNano())
	s.captureTick(ctx, now)
	if stoppedPatch(*patches) {
		t.Error("idleTimeout=0 must leave sessions to expire on their own")
	}
}

// Only viewer traffic resets the idle clock: /api and the front /ws do,
// worker ingest, probes and metrics scrapes don't.
func TestTrackViewers(t *testing.T) {
	s := New(discardLogger(), Options{})
	h := s.handler()
	for path, counts := range map[string]bool{
		"/api/stats": true, "/api/capture/session": true,
		"/healthz": false, "/metrics": false, "/ws/worker": false,
	} {
		s.lastViewer.Store(0)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		if got := s.lastViewer.Load() != 0; got != counts {
			t.Errorf("%s: counted as viewer = %v, want %v", path, got, counts)
		}
	}
}

// While capture is stopped the resolver must not re-list the cluster.
func TestResolverIdlesWhileCaptureStopped(t *testing.T) {
	s, _ := runningCaptureServer(t, 0)
	s.captureStopped.Store(true)
	if s.resolver.active() {
		t.Error("resolver active while capture is stopped")
	}
	s.captureTick(context.Background(), time.Now()) // observes the running session
	if !s.resolver.active() {
		t.Error("resolver still idle after the session was observed running")
	}
}
