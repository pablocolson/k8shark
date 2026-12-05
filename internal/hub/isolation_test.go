package hub

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/pablocolson/k8shark/pkg/api"
)

func TestIngressInventory(t *testing.T) {
	const selector = "app.kubernetes.io/name=traefik,app.kubernetes.io/instance in (edge, public)"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("inventory must be read-only: %s", r.Method)
		}
		switch r.URL.Path {
		case "/apis/networking.k8s.io/v1/ingresses":
			if r.URL.Query().Get("continue") == "" {
				fmt.Fprint(w, `{"metadata":{"continue":"next token"},"items":[{"metadata":{"namespace":"shop"},"spec":{"rules":[{"host":"*.shop.example","http":{"paths":[{"backend":{"service":{"name":"store"}}}]}}]}}]}`)
			} else {
				if r.URL.Query().Get("continue") != "next token" || r.URL.Query().Has("resourceVersion") {
					t.Errorf("bad continuation: %v", r.URL.Query())
				}
				fmt.Fprint(w, `{"items":[{"metadata":{"namespace":"shop"},"spec":{"rules":[{"host":"store.example","http":{"paths":[{"backend":{"service":{"name":"store"}}},{"backend":{"service":{"name":"promo"}}}]}}]}}]}`)
			}
		case "/apis/traefik.io/v1alpha1/ingressroutes":
			fmt.Fprint(w, "{\"items\":[{\"metadata\":{\"namespace\":\"edge\"},\"spec\":{\"routes\":[{\"match\":\"(Host(`a.example`) || Host(`b.example`)) && !Host(`no.example`) && PathPrefix(`/v1`)\",\"services\":[{\"name\":\"api\",\"namespace\":\"platform\"},{\"name\":\"split\",\"kind\":\"TraefikService\"}]}]}}]}")
		case "/apis/traefik.io/v1alpha1/ingressroutetcps":
			fmt.Fprint(w, "{\"items\":[{\"metadata\":{\"namespace\":\"data\"},\"spec\":{\"routes\":[{\"match\":\"HostSNI(`tcp.example`) || HostSNI(`*`)\",\"services\":[{\"name\":\"db\"}]}]}}]}")
		case "/apis/traefik.containo.us/v1alpha1/ingressroutes":
			fmt.Fprint(w, `{"items":[{"metadata":{"namespace":"legacy"},"spec":{"routes":[{"match":"Host(\"old.example\", \"alias.example\")","services":[{"name":"old"}]}]}}]}`)
		case "/apis/traefik.containo.us/v1alpha1/ingressroutetcps":
			http.NotFound(w, r)
		case "/api/v1/namespaces/edge/services", "/api/v1/namespaces/edge/pods":
			if r.URL.Query().Get("labelSelector") != selector {
				t.Errorf("selector not preserved: %v", r.URL.Query())
			}
			if strings.HasSuffix(r.URL.Path, "/pods") {
				fmt.Fprint(w, `{"items":[{"status":{"podIP":"10.0.0.8","podIPs":[{"ip":"2001:db8::8"}]}},{"spec":{"hostNetwork":true},"status":{"podIP":"10.0.0.9"}}]}`)
			} else {
				fmt.Fprint(w, `{"items":[{"spec":{"loadBalancerIP":"192.0.2.2","externalIPs":["192.0.2.3"]},"status":{"loadBalancer":{"ingress":[{"ip":"192.0.2.4"},{"hostname":"elb.example"}]}}}]}`)
			}
		default:
			t.Errorf("unexpected list path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	r := &resolver{api: ts.URL, client: ts.Client(), log: discardLogger()}
	i := loadIngressInventory(t.Context(), r, IsolationOptions{
		HostsFromIngress: true, HostsFromIngressRoute: true, IngressNamespace: "edge", IngressSelector: selector,
	})
	for host, ns := range map[string]string{
		"x.shop.example": "shop", "x.y.shop.example": "", "STORE.EXAMPLE.:80": "shop",
		"a.example": "platform", "b.example": "platform", "no.example": "",
		"tcp.example": "data", "old.example": "legacy", "alias.example": "legacy", "*": "",
	} {
		if got := i.match(host); got.ns != ns || got.ambiguous {
			t.Errorf("%s matched %+v, want %q", host, got, ns)
		}
	}
	if len(i.hosts["store.example"]) != 2 || len(i.controller) != 2 || len(i.publicIPs) != 3 ||
		len(i.errors) != 1 || !strings.Contains(i.errors[0], "CRD absent") {
		t.Fatalf("unexpected inventory: %+v", i)
	}
}

func TestIngressInventoryPartialRBAC(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/networking.k8s.io/v1/ingresses":
			http.Error(w, "denied", http.StatusForbidden)
		case "/api/v1/services":
			fmt.Fprint(w, `{"items":[{"spec":{"externalIPs":["192.0.2.10"]}}]}`)
		default:
			fmt.Fprint(w, `{"items":[]}`)
		}
	}))
	defer ts.Close()
	r := &resolver{api: ts.URL, client: ts.Client(), log: discardLogger()}
	i := loadIngressInventory(t.Context(), r, IsolationOptions{HostsFromIngress: true})
	if !i.ready || i.ipTargetsOK || len(i.publicIPs) != 1 || len(i.errors) != 1 || !strings.Contains(i.errors[0], "HTTP 403 (check hub RBAC)") {
		t.Fatalf("unexpected partial inventory: %+v", i)
	}
}

func TestNamespaceCrossingSignals(t *testing.T) {
	const src, controller, backend, service, public = "10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4", "192.0.2.10"
	x := newIsolation(newResolver(discardLogger()), IsolationOptions{
		Enabled: true, AllowedNamespaces: []string{"dst:kube-system", "src:edge", "monitoring"},
		AllowedPairs: []string{"backend->client"},
	})
	x.r.setByIP(map[string]ref{
		src: {namespace: "client", pod: true}, controller: {namespace: "edge", pod: true},
		backend: {namespace: "backend", pod: true}, service: {namespace: "client"},
	})
	i := newIngressInventory()
	i.ready, i.ipTargetsOK = true, true
	i.add("api.example", "backend", "api")
	addIP(i.controller, controller)
	addIP(i.publicIPs, public)
	x.inv.Store(i)

	httpEntry := func(host, headers string) api.Payload {
		t.Helper()
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET / HTTP/1.1\r\nHost: " + host + "\r\n" + headers + "\r\n")))
		if err != nil {
			t.Fatal(err)
		}
		h := map[string]string{}
		for name := range r.Header {
			h[name] = r.Header.Get(name)
		}
		return api.Payload{Method: r.Method, Host: r.Host, Headers: h}
	}
	call := func(proto api.Protocol, srcIP, srcNS, dstIP, dstNS string) api.Entry {
		return api.Entry{Protocol: proto, Source: api.Endpoint{IP: srcIP, Namespace: srcNS}, Destination: api.Endpoint{IP: dstIP, Namespace: dstNS}}
	}
	dns := call(api.ProtocolDNS, src, "client", "10.0.0.53", "kube-system")
	packet := &layers.DNS{ID: 1, Questions: []layers.DNSQuestion{{Name: []byte("Api.Example"), Type: layers.DNSTypeA, Class: layers.DNSClassIN}}}
	buf := gopacket.NewSerializeBuffer()
	if err := packet.SerializeTo(buf, gopacket.SerializeOptions{FixLengths: true}); err != nil {
		t.Fatal(err)
	}
	var decoded layers.DNS
	if err := decoded.DecodeFromBytes(buf.Bytes(), gopacket.NilDecodeFeedback); err != nil {
		t.Fatal(err)
	}
	dns.Request.DNS = &api.DNSDetail{Questions: []api.DNSQuestion{{Name: string(decoded.Questions[0].Name), Type: "A"}}}
	httpCall := call(api.ProtocolHTTP, src, "client", public, "")
	httpCall.Request = httpEntry("API.example.:443", "")
	tlsCall := call(api.ProtocolTCP, src, "client", "203.0.113.8", "")
	tlsCall.L4 = &api.L4Info{TLS: &api.TLSInfo{SNI: clientHelloSNI(t, "api.example")}}
	lb := call(api.ProtocolUDP, src, "client", public, "")
	proxy := call(api.ProtocolHTTP, controller, "edge", backend, "backend")
	proxy.Request = httpEntry("api.example", "X-Forwarded-For: 10.0.0.1, 198.51.100.1\r\n")
	realIP := proxy
	realIP.Request = httpEntry("api.example", "X-Real-IP: 10.0.0.1\r\n")
	spoof := httpCall
	spoof.Source.IP = service
	snat := proxy
	snat.Request = httpEntry("api.example", "X-Forwarded-For: 198.51.100.1, 10.0.0.1\r\n")
	hubble := call(api.ProtocolCilium, backend, "backend", src, "client")
	hubble.Policy = &api.PolicyVerdict{Verdict: "FORWARDED"}
	for _, tt := range []struct {
		name string
		e    api.Entry
		want []api.NamespaceCrossing
	}{
		{"dns resolver and hairpin", dns, []api.NamespaceCrossing{
			{Src: "client", Dst: "kube-system", Via: "direct", Expected: true, Signals: []string{"namespaces"}},
			{Src: "client", Dst: "backend", Via: "ingress", Signals: []string{"dns"}},
		}},
		{"http and lb", httpCall, []api.NamespaceCrossing{{Src: "client", Dst: "backend", Via: "ingress", Signals: []string{"http-host", "ingress-ip"}}}},
		{"sni", tlsCall, []api.NamespaceCrossing{{Src: "client", Dst: "backend", Via: "ingress", Signals: []string{"tls-sni"}}}},
		{"lb only", lb, []api.NamespaceCrossing{{Src: "client", Dst: "backend", Via: "ingress", Signals: []string{"ingress-ip"}}}},
		{"forwarded first hop", proxy, []api.NamespaceCrossing{
			{Src: "edge", Dst: "backend", Via: "direct", Expected: true, Signals: []string{"namespaces"}},
			{Src: "client", Dst: "backend", Via: "ingress", Signals: []string{"forwarded-ip"}},
		}},
		{"real ip", realIP, []api.NamespaceCrossing{
			{Src: "edge", Dst: "backend", Via: "direct", Expected: true, Signals: []string{"namespaces"}},
			{Src: "client", Dst: "backend", Via: "ingress", Signals: []string{"forwarded-ip"}},
		}},
		{"not a pod", spoof, nil},
		{"snat does not trust later hops", snat, []api.NamespaceCrossing{
			{Src: "edge", Dst: "backend", Via: "direct", Expected: true, Signals: []string{"namespaces"}},
		}},
		{"native hubble directional allowlist", hubble, []api.NamespaceCrossing{
			{Src: "backend", Dst: "client", Via: "direct", Expected: true, Signals: []string{"namespaces"}},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x.annotate(&tt.e)
			if !slices.EqualFunc(tt.e.Crossings, tt.want, func(a, b api.NamespaceCrossing) bool {
				return edgeKey(a) == edgeKey(b) && slices.Equal(a.Signals, b.Signals)
			}) {
				t.Fatalf("got %+v, want %+v", tt.e.Crossings, tt.want)
			}
		})
	}
	i.add("another.example", "other", "other")
	x.annotate(&lb)
	if len(lb.Crossings) != 0 || !lb.IngressAmbiguous {
		t.Fatalf("shared public IP must not invent a target: %+v", lb)
	}
	i.add("api.example", "other", "other")
	x.annotate(&tlsCall)
	if len(tlsCall.Crossings) != 0 || !tlsCall.IngressAmbiguous {
		t.Fatalf("shared hostname must not invent a target: %+v", tlsCall)
	}
}

func clientHelloSNI(t *testing.T, name string) string {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	deadline := time.Now().Add(2 * time.Second)
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := server.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	ch := make(chan error, 1)
	go func() {
		ch <- tls.Client(client, &tls.Config{ServerName: name, MinVersion: tls.VersionTLS12}).Handshake()
	}()
	var sni string
	tlsServer := tls.Server(server, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			sni = hello.ServerName
			return nil, fmt.Errorf("stop after ClientHello")
		},
	})
	if err := tlsServer.Handshake(); err == nil || !strings.Contains(err.Error(), "stop after ClientHello") {
		t.Fatalf("TLS handshake: %v", err)
	}
	<-ch
	if sni == "" {
		t.Fatal("wire ClientHello did not contain SNI")
	}
	return sni
}

func TestNamespaceFlowsEndpoint(t *testing.T) {
	s := New(discardLogger(), Options{Isolation: IsolationOptions{
		Enabled: true, Demo: true, AllowedNamespaces: []string{"dst:kube-system"},
	}})
	t0 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	add := func(id string, offset time.Duration, e api.Entry) {
		e.ID, e.Timestamp = id, t0.Add(offset)
		s.ingest(&e)
	}
	verdict := func(dst, v string) api.Entry {
		return api.Entry{Protocol: api.ProtocolCilium, Source: api.Endpoint{Namespace: "shop"},
			Destination: api.Endpoint{Namespace: dst}, Policy: &api.PolicyVerdict{Verdict: v}}
	}
	add("before", -time.Nanosecond, verdict("platform", "FORWARDED"))
	add("at-since", 0, verdict("platform", "FORWARDED"))
	add("dropped", time.Second, verdict("platform", "DROPPED"))
	add("audit", 2*time.Second, verdict("platform", "AUDIT"))
	add("expected", 3*time.Second, verdict("kube-system", "FORWARDED"))
	add("two-crossings", 4*time.Second, api.Entry{
		Protocol: api.ProtocolHTTP, Source: api.Endpoint{IP: "10.0.1.10", Namespace: "shop"},
		Destination: api.Endpoint{IP: "192.0.2.10", Namespace: "kube-system"},
		Request:     api.Payload{Host: "auth.demo.example"},
	})
	add("at-until", 5*time.Second, verdict("platform", "FORWARDED"))

	ts := httptest.NewServer(s.handler())
	defer ts.Close()
	base := url.Values{"since": {t0.Format(time.RFC3339Nano)}, "until": {t0.Add(5 * time.Second).Format(time.RFC3339Nano)}}
	get := func(q url.Values) namespaceFlows {
		t.Helper()
		res, err := ts.Client().Get(ts.URL + "/api/namespaces/flows?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var decoded namespaceFlows
		if res.StatusCode != 200 {
			t.Fatalf("status: %d", res.StatusCode)
		}
		if err := json.NewDecoder(res.Body).Decode(&decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	result := get(base)
	if len(result.Edges) != 3 || !slices.Equal(result.Namespaces, []string{"kube-system", "platform", "shop"}) ||
		result.Inventory.Hosts != 1 || result.Coverage.UnexpectedForwarded != 1 ||
		result.Coverage.UnexpectedAudit != 1 || result.Coverage.IngressObservations != 1 {
		t.Fatalf("aggregate: %+v", result)
	}
	direct := result.Edges[0]
	if direct.Via != "direct" || direct.Count != 3 || direct.Protocols[api.ProtocolCilium] != 3 ||
		direct.Verdicts.Forwarded != 1 || direct.Verdicts.Dropped != 1 || direct.Verdicts.Audit != 1 ||
		!direct.FirstSeen.Equal(t0) || !direct.LastSeen.Equal(t0.Add(2*time.Second)) ||
		!slices.Contains(direct.ExampleIDs, "at-since") || slices.Contains(direct.ExampleIDs, "at-until") {
		t.Fatalf("direct edge: %+v", direct)
	}
	base.Set("unexpectedOnly", "true")
	if got := get(base); len(got.Edges) != 2 || slices.Contains(got.Namespaces, "kube-system") {
		t.Fatalf("unexpected filter: %+v", got)
	}
	base.Del("unexpectedOnly")
	base.Set("filter", `crossing.via == ingress and crossing.expected == false and crossing.signal in ("ingress-ip")`)
	if got := get(base); len(got.Edges) != 1 || got.Edges[0].Via != "ingress" {
		t.Fatalf("scoped filter: %+v", got)
	}
	entry := s.store.get("two-crossings")
	for expr, want := range map[string]bool{
		base.Get("filter"): true,
		`crossing.via == ingress and crossing.signal != ingress-ip`:                                  false,
		`crossing.via == ingress and crossing.signal == ingress-ip and crossing.signal == http-host`: true,
		`crossing.via == ingress and crossing.dst == kube-system`:                                    false,
	} {
		pred, err := CompileFilter(expr)
		if err != nil || pred(entry) != want {
			t.Fatalf("pivot %s = %v, want %v", expr, err, want)
		}
	}
	res, err := ts.Client().Get(ts.URL + "/api/namespaces/flows?unexpectedOnly=maybe")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid query status = %d", res.StatusCode)
	}
}

func TestNamespaceCrossingMetricCardinality(t *testing.T) {
	s := New(discardLogger(), Options{Isolation: IsolationOptions{Enabled: true}, BufferSize: 1})
	for n := range maxCrossingMetricLabels + 10 {
		s.ingest(&api.Entry{ID: fmt.Sprint(n), Protocol: api.ProtocolTCP, Timestamp: time.Now(),
			Source: api.Endpoint{Namespace: fmt.Sprintf("source-%d", n)}, Destination: api.Endpoint{Namespace: "backend"}})
	}
	s.ingest(&api.Entry{ID: "repeat", Protocol: api.ProtocolTCP, Timestamp: time.Now(),
		Source: api.Endpoint{Namespace: "source-0"}, Destination: api.Endpoint{Namespace: "backend"}})
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, err := io.ReadAll(w.Result().Body)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`k8shark_namespace_crossing_total{src_namespace="source-0",dst_namespace="backend",via="direct",expected="false"} 2`,
		`k8shark_namespace_crossing_total{src_namespace="other",dst_namespace="other",via="direct",expected="false"} 10`,
		`k8shark_namespace_crossing_overflow_total 10`,
	}
	for _, line := range want {
		if !strings.Contains(string(body), line+"\n") {
			t.Error("missing metric", line)
		}
	}
	if got := strings.Count(string(body), "k8shark_namespace_crossing_total{"); got != maxCrossingMetricLabels+1 {
		t.Fatalf("label sets: %d, want %d", got, maxCrossingMetricLabels+1)
	}
}
