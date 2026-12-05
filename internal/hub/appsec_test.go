package hub

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pablocolson/k8shark/pkg/api"
)

func appSecTestEntry(id string) *api.Entry {
	return &api.Entry{
		ID: id, Protocol: api.ProtocolHTTP, Timestamp: time.Now().UTC(),
		Source:  api.Endpoint{IP: "10.244.1.2", Namespace: "shop"},
		Request: api.Payload{Method: http.MethodPost, Path: "/checkout?item=a%2Fb", Host: "cart.shop:8080"},
	}
}

func TestAppSecVerifiesHTTPSWithOptionalCA(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"action":"allow"}`)
	}))
	defer ts.Close()
	e := appSecTestEntry("tls")
	m, err := newAppSecMirror(discardLogger(), AppSecOptions{URL: ts.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if action, status, kind := m.check(t.Context(), e); action != "" || status != 0 || kind != "transport" {
		t.Errorf("untrusted HTTPS endpoint produced action %q, status %d, kind %q", action, status, kind)
	}
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err = newAppSecMirror(discardLogger(), AppSecOptions{URL: ts.URL, CAFile: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if action, _, _ := m.check(t.Context(), e); action != "allow" {
		t.Errorf("trusted HTTPS endpoint produced action %q", action)
	}
}

func TestAppSecSkipsRewrittenTrafficToDialedEndpoint(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"action":"allow"}`)
	}))
	defer ts.Close()
	entry := appSecTestEntry("normal")
	m, err := newAppSecMirror(discardLogger(), AppSecOptions{
		URL: strings.Replace(ts.URL, "127.0.0.1", "localhost", 1), AllowInsecureHTTP: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := m.check(t.Context(), entry); got != "allow" {
		t.Fatalf("localhost check returned %q", got)
	}
	ap := netip.MustParseAddrPort(strings.TrimPrefix(ts.URL, "http://"))
	rewritten := appSecTestEntry("rewritten")
	rewritten.Destination = api.Endpoint{IP: ap.Addr().String(), Port: int(ap.Port())}
	m.enqueue(rewritten)
	if m.loops.Load() != 1 || len(m.queue) != 0 {
		t.Fatal("traffic to the mirror's resolved peer must be excluded before queuing")
	}
}

func TestAppSecRequiresHTTPSByDefault(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	opts := AppSecOptions{URL: "http://127.0.0.1:7422"}
	if _, err := newAppSecMirror(discardLogger(), opts, nil); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("want explicit HTTPS requirement, got %v", err)
	}
}

func TestAppSecScopeDoesNotConsumeQueueCapacity(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	m, err := newAppSecMirror(discardLogger(), AppSecOptions{URL: "https://127.0.0.1:7422", Filter: `src.namespace == shop`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	noise := appSecTestEntry("outside")
	noise.Source.Namespace = "other"
	for range appSecQueueSize {
		m.enqueue(noise)
	}
	m.enqueue(appSecTestEntry("inside"))
	select {
	case e := <-m.queue:
		if e.ID != "inside" {
			t.Errorf("queued %s before the in-scope entry", e.ID)
		}
	default:
		t.Fatal("wanted one in-scope entry")
	}
	if m.outside.Load() != appSecQueueSize || m.dropped.Load() != 0 {
		t.Fatal("filter exclusions must not count as queue drops")
	}
}

func TestAppSecRequestProtocol(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	for _, tt := range []struct {
		name, body, method, forwarded string
	}{
		{"bodyless", "", http.MethodGet, ""},
		{"truncated", "abcdefghij", http.MethodPost, "abcde"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := appSecTestEntry("wire")
			e.Request.Body = tt.body
			e.Request.HTTP = &api.HTTPDetail{Version: "HTTP/1.0"}
			e.Request.Headers = map[string]string{
				"user-agent": "captured-client", "authorization": "[REDACTED]", "cookie": "[REDACTED]",
				"content-type": "application/json", "content-encoding": "gzip", "content-length": "1234",
				"x-forwarded-for": "192.0.2.10", "x-crowdsec-appsec-ip": "192.0.2.11",
				"x-crowdsec-appsec-transaction-id": "not-ours",
				"connection":                       "x-local", "x-local": "hop-only",
			}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if r.Method != tt.method || r.RequestURI != "/check" || r.Host != fmt.Sprint(r.Context().Value(http.LocalAddrContextKey)) {
					t.Errorf("check method=%s URI=%s host=%s", r.Method, r.RequestURI, r.Host)
				}
				if string(body) != tt.forwarded || r.ContentLength != int64(len(tt.forwarded)) {
					t.Errorf("body=%q content length=%d", body, r.ContentLength)
				}
				for name, want := range map[string]string{
					"X-Crowdsec-Appsec-Ip": "10.244.1.2", "X-Crowdsec-Appsec-Uri": "/checkout?item=a%2Fb",
					"X-Crowdsec-Appsec-Host": "cart.shop:8080", "X-Crowdsec-Appsec-Verb": "POST",
					"X-Crowdsec-Appsec-User-Agent": "captured-client", "X-Crowdsec-Appsec-Http-Version": "10",
					"X-Crowdsec-Appsec-Api-Key": "fake-key",
					"User-Agent":                "captured-client", "Content-Type": "application/json", "Authorization": "",
					"Cookie": "", "X-Forwarded-For": "",
					"Connection": "", "X-Local": "", "Content-Encoding": "", "X-Crowdsec-Appsec-Transaction-Id": "",
				} {
					if got := r.Header.Get(name); got != want {
						t.Errorf("%s=%q, want %q", name, got, want)
					}
				}
				_, _ = io.WriteString(w, `{"action":"allow"}`)
			}))
			defer ts.Close()
			m, err := newAppSecMirror(slog.Default(), AppSecOptions{URL: ts.URL + "/check", AllowInsecureHTTP: true, MaxBodyBytes: 5}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if action, status, kind := m.check(t.Context(), e); action != "allow" || status != 200 || kind != "" {
				t.Fatalf("check = %q, %d, %q", action, status, kind)
			}
		})
	}
}

func TestAppSecVerdicts(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	for _, tt := range []struct {
		name      string
		status    int
		response  string
		action    string
		errorKind string
	}{
		{"allow", 200, `{"action":"allow"}`, "allow", ""},
		{"ban", 403, `{"action":"ban","http_status":451}`, "ban", ""},
		{"captcha", 403, `{"action":"captcha","http_status":403}`, "captcha", ""},
		{"challenge", 403, `{"action":"challenge","http_status":200,"user_body_content":"ignored"}`, "challenge", ""},
		{"custom response codes", 422, `{"action":"ban","http_status":403}`, "ban", ""},
		{"custom action", 403, `{"action":"unknown"}`, "other", ""},
		{"invalid JSON", 403, "invalid", "error", "protocol"},
		{"incorrect endpoint", 404, "404 page not found", "error", "protocol"},
		{"unauthorized", 401, "null", "error", "unauthorized"},
		{"upstream", 500, "null", "error", "upstream"},
		{"timeout", 0, "", "error", "timeout"},
		{"redirect refused", 307, "", "error", "protocol"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var redirected atomic.Bool
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					redirected.Store(true)
				}
				if tt.status == 0 {
					<-r.Context().Done()
					return
				}
				if tt.status == 307 {
					http.Redirect(w, r, "/must-not-follow", tt.status)
					return
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.response)
			}))
			defer ts.Close()
			var verdict *api.AppSecVerdict
			opts := AppSecOptions{URL: ts.URL, AllowInsecureHTTP: true}
			if tt.status == 0 {
				opts.Timeout = 50 * time.Millisecond
			}
			m, err := newAppSecMirror(slog.Default(), opts, func(_ *api.Entry, v *api.AppSecVerdict) { verdict = v })
			if err != nil {
				t.Fatal(err)
			}
			m.inspect(t.Context(), appSecTestEntry("verdict"))
			if verdict == nil || verdict.Action != tt.action || verdict.HTTPStatus != tt.status || verdict.CheckedAt.IsZero() {
				t.Fatalf("unexpected verdict: %+v", verdict)
			}
			if redirected.Load() || m.mirrored.Load() != 1 || m.verdicts[tt.action].Load() != 1 {
				t.Fatal("wrong request count, verdict count, or redirect followed")
			}
			if tt.errorKind != "" && (m.errors[tt.errorKind].Load() != 1 || !strings.HasPrefix(m.status().LastError, tt.errorKind)) {
				t.Fatalf("error %q not reflected in status and counters: %+v", tt.errorKind, m.status())
			}
		})
	}
}

func TestAppSecConfiguration(t *testing.T) {
	t.Setenv(appSecKeyEnv, "")
	log := slog.Default()
	if m, err := newAppSecMirror(log, AppSecOptions{}, nil); m != nil || err != nil {
		t.Fatalf("empty configuration should disable mirror, got %v, %v", m != nil, err)
	}
	if err := New(log, Options{AppSec: AppSecOptions{URL: "https://localhost:7422"}}).Run(t.Context(), "invalid"); err == nil ||
		!strings.Contains(err.Error(), appSecKeyEnv) {
		t.Fatalf("enabled mirror should fail startup without a key, got %v", err)
	}
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte("file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := AppSecOptions{URL: "https://appsec.example:7422", APIKeyFile: file}
	m, err := newAppSecMirror(log, opts, nil)
	if err != nil || m.key != "file-key" || m.opts.URL != "https://appsec.example:7422/" {
		t.Fatalf("couldn't configure mirror using key file: %v", err)
	}
	opts.Filter = "nonexistent == http"
	if _, err := newAppSecMirror(log, opts, nil); err == nil || !strings.Contains(err.Error(), "AppSec filter") {
		t.Fatalf("invalid filter accepted: %v", err)
	}
}

func TestAppSecQueueAndConcurrency(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	started := make(chan struct{}, 10)
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, `{"action":"allow"}`)
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(func() { close(release) })
	s := New(slog.Default(), Options{AppSec: AppSecOptions{
		URL: ts.URL, AllowInsecureHTTP: true, RatePerSecond: 10000, MaxConcurrency: 2, Timeout: 30 * time.Second,
	}})
	startAppSecTestMirror(t, s.appSec)
	s.ingest(appSecTestEntry("one"))
	s.ingest(appSecTestEntry("two"))
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for concurrent checks")
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range appSecQueueSize + 10 {
			s.ingest(appSecTestEntry(fmt.Sprintf("queued-%d", i)))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ingest waited for the AppSec endpoint")
	}
	if n := s.appSec.dropped.Load(); n < 9 || n > 10 {
		t.Fatalf("queue should have dropped 9-10 entries (one may be held by dispatcher), got %d", n)
	}
	if n := s.appSec.mirrored.Load(); n != 2 {
		t.Fatalf("dispatched %d checks while both slots were blocked", n)
	}
}

func TestAppSecFilterAndRate(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	type check struct {
		at   time.Time
		path string
	}
	checks := make(chan check, 10)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks <- check{time.Now(), r.Header.Get("X-Crowdsec-Appsec-Uri")}
		_, _ = io.WriteString(w, `{"action":"allow"}`)
	}))
	defer ts.Close()
	s := New(slog.Default(), Options{AppSec: AppSecOptions{
		URL: ts.URL + "/match/check", AllowInsecureHTTP: true, Filter: `src.namespace == shop and request.path startswith "/match"`,
		RatePerSecond: 5, MaxConcurrency: 2,
	}})
	startAppSecTestMirror(t, s.appSec)
	unmatched := appSecTestEntry("skip")
	unmatched.Source.Namespace = "other"
	unmatched.Request.Path = "/match/nope"
	withoutRequest := appSecTestEntry("missing")
	withoutRequest.Request.Method = ""
	nonHTTP := appSecTestEntry("redis")
	nonHTTP.Protocol = api.ProtocolRedis
	recaptured := appSecTestEntry("recaptured")
	recaptured.Request.Path = "/match/check"
	recaptured.Request.Host = strings.TrimPrefix(ts.URL, "http://")
	recaptured.Request.Headers = map[string]string{
		"X-Crowdsec-Appsec-Ip": "10.244.1.1", "x-crowdsec-appsec-api-key": "[REDACTED]",
		"x-crowdsec-appsec-uri": "/match/a", "X-Crowdsec-Appsec-Verb": "GET",
	}
	for _, e := range []*api.Entry{unmatched, withoutRequest, nonHTTP, recaptured} {
		s.ingest(e)
	}
	for _, suffix := range []string{"a", "b", "c"} {
		e := appSecTestEntry(suffix)
		e.Request.Path = "/match/" + suffix
		e.Request.Headers = recaptured.Request.Headers // reserved metadata alone can't suppress inspection
		s.ingest(e)
	}
	var prev time.Time
	for _, suffix := range []string{"a", "b", "c"} {
		select {
		case got := <-checks:
			if got.path != "/match/"+suffix || (!prev.IsZero() && got.at.Sub(prev) < 180*time.Millisecond) {
				t.Fatalf("unexpected check: path=%s, gap=%s", got.path, got.at.Sub(prev))
			}
			prev = got.at
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for paced checks")
		}
	}
}

func TestAppSecLateVerdict(t *testing.T) {
	t.Setenv(appSecKeyEnv, "fake-key")
	release := make(chan struct{})
	appsec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"action":"ban","http_status":403}`)
	}))
	defer appsec.Close()
	s := New(slog.Default(), Options{AppSec: AppSecOptions{URL: appsec.URL, AllowInsecureHTTP: true, Timeout: 10 * time.Second}})
	startAppSecTestMirror(t, s.appSec)
	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	front := dialAppSecFront(t, ws)
	filtered := dialAppSecFront(t, ws+"?filter="+url.QueryEscape("appsec.action == ban"))
	e := appSecTestEntry("late")
	e.AppSec = &api.AppSecVerdict{Action: "allow"} // workers cannot supply verdicts
	s.ingest(e)
	original := s.store.get(e.ID)
	if original.AppSec != nil {
		t.Fatal("the unverified worker verdict was stored")
	}
	if got := readAppSecEntry(t, front); got.AppSec != nil {
		t.Fatalf("initial broadcast contained a verdict: %+v", got)
	}
	close(release)
	for _, conn := range []*websocket.Conn{front, filtered} {
		got := readAppSecEntry(t, conn)
		if got.ID != e.ID || got.Seq != original.Seq || got.AppSec == nil || got.AppSec.Action != "ban" {
			t.Fatalf("expected a correction carrying the verdict: %+v", got)
		}
	}
	if updated := s.store.get(e.ID); updated == original || updated.AppSec == nil || original.AppSec != nil {
		t.Fatal("original entry was mutated or updated copy was not stored")
	}
	body := appSecAPI(t, s, "/api/entries?filter="+url.QueryEscape("appsec.action == ban"))
	var entries []api.Entry
	if err := json.Unmarshal([]byte(body), &entries); err != nil || len(entries) != 1 || entries[0].AppSec == nil || entries[0].AppSec.Action != "ban" {
		t.Fatalf("REST cached entry did not include verdict: %s (%v)", body, err)
	}
	if s.statsSnapshot().TotalEntries != 1 {
		t.Fatal("the correction was counted as a second capture")
	}
	metrics := appSecAPI(t, s, "/metrics")
	for _, want := range []string{"k8shark_hub_appsec_mirrored_total 1", `k8shark_hub_appsec_verdicts_total{action="ban"} 1`} {
		if !strings.Contains(metrics, want) {
			t.Errorf("missing metric %q", want)
		}
	}
	status := appSecAPI(t, s, "/api/appsec")
	if !strings.Contains(status, `"enabled":true`) || !strings.Contains(status, appsec.URL) {
		t.Fatalf("unexpected AppSec status: %s", status)
	}
	for _, want := range []string{`"mirrored":1`, `"ban":1`, `"filter":"protocol == http"`} {
		if !strings.Contains(status, want) {
			t.Errorf("AppSec status %s lacks %s", status, want)
		}
	}
	disabled := New(slog.Default(), Options{})
	if got := appSecAPI(t, disabled, "/api/appsec"); strings.TrimSpace(got) != `{"enabled":false,"mirrored":0,"dropped":0}` {
		t.Errorf("disabled AppSec status = %s", got)
	}
}

func TestAppSecVerdictDoesNotReplaceNewerEntry(t *testing.T) {
	s := New(slog.Default(), Options{BufferSize: 1})
	original := appSecTestEntry("same")
	s.ingest(original)
	newer := appSecTestEntry("same")
	s.ingest(newer)
	s.applyAppSecVerdict(original, &api.AppSecVerdict{Action: "ban"})
	if got := s.store.get("same"); got != newer || got.AppSec != nil {
		t.Fatal("late verdict replaced a newer entry with the same ID")
	}
}

func startAppSecTestMirror(t *testing.T, m *appSecMirror) {
	t.Helper()
	if m == nil {
		t.Fatal("mirror wasn't configured")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func dialAppSecFront(t *testing.T, ws string) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.DialContext(t.Context(), ws, nil)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var ready api.Envelope
	if err := conn.ReadJSON(&ready); err != nil || ready.Type != api.MsgStats {
		t.Fatalf("waiting for front registration: frame=%s err=%v", ready.Type, err)
	}
	return conn
}

func readAppSecEntry(t *testing.T, conn *websocket.Conn) api.Entry {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		var msg api.Envelope
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatal(err)
		}
		if len(msg.Entries) != 0 {
			return *msg.Entries[0]
		}
	}
}

func appSecAPI(t *testing.T, s *Server, path string) string {
	t.Helper()
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
	}
	return w.Body.String()
}
