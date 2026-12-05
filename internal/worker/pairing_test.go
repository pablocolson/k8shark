package worker

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/gopacket/layers"
	"github.com/pablocolson/k8shark/pkg/api"
)

func TestHTTPPairingBacklogDoesNotShift(t *testing.T) {
	s := newSink("", "", "n", discardLogger())
	s.ch = make(chan *api.Entry, reqBacklogCap+4)
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40000, 80)

	var requests strings.Builder
	for i := 0; i <= reqBacklogCap; i++ {
		fmt.Fprintf(&requests, "GET /%d HTTP/1.1\r\nHost: x\r\n\r\n", i)
	}
	p.consumeHTTP(rNet, rTr, strings.NewReader(requests.String()))
	p.consumeHTTP(sNet, sTr, strings.NewReader("HTTP/1.1 500 Error\r\nContent-Length: 0\r\n\r\n"+
		"HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))

	var requestsSeen, responsesSeen int
	for _, e := range drain(s) {
		switch {
		case e.Request.Path != "" && e.Response.StatusCode != 0:
			t.Errorf("paired %s with %d after the backlog overflowed", e.Request.Path, e.Response.StatusCode)
		case e.Request.Path != "":
			requestsSeen++
			if e.Pairing != api.PairingUnpairedRequest || e.PairingReason != pairingBacklog {
				t.Errorf("request %s: pairing = %q (%q)", e.Request.Path, e.Pairing, e.PairingReason)
			}
		case e.Response.StatusCode != 0:
			responsesSeen++
			if e.Pairing != api.PairingUnpairedResponse || e.PairingReason != pairingBacklog {
				t.Errorf("response %d: pairing = %q (%q)", e.Response.StatusCode, e.Pairing, e.PairingReason)
			}
		}
	}
	if requestsSeen != reqBacklogCap+1 || responsesSeen != 2 {
		t.Errorf("got %d standalone requests and %d standalone responses, want %d and 2",
			requestsSeen, responsesSeen, reqBacklogCap+1)
	}
}

func TestHTTPPairingExpiryDoesNotShift(t *testing.T) {
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40000, 80)
	key := connKey(rNet, rTr)
	p.addPairingStream(key, true)
	defer p.removePairingStream(key, true)
	p.consumeHTTP(rNet, rTr, strings.NewReader("GET /old HTTP/1.1\r\nHost: x\r\n\r\n"+
		"GET /fresh HTTP/1.1\r\nHost: x\r\n\r\n"))
	p.mu.Lock()
	p.conns[key].reqs[0].ts = time.Now().Add(-livePendingTimeout - time.Minute)
	p.mu.Unlock()
	p.gc()
	p.gc() // a second sweep must not restore pairing on a live connection
	p.consumeHTTP(rNet, rTr, strings.NewReader("GET /later HTTP/1.1\r\nHost: x\r\n\r\n"))
	p.consumeHTTP(sNet, sTr, strings.NewReader("HTTP/1.1 500 Error\r\nContent-Length: 0\r\n\r\n"+
		"HTTP/1.1 404 Missing\r\nContent-Length: 0\r\n\r\n"+
		"HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))

	wantRequests := map[string]bool{"/old": true, "/fresh": true, "/later": true}
	wantResponses := map[int]bool{500: true, 404: true, 200: true}
	for _, e := range drain(s) {
		switch {
		case e.Request.Path != "" && e.Response.StatusCode != 0:
			t.Errorf("paired %s with %d after a pending request expired", e.Request.Path, e.Response.StatusCode)
		case wantRequests[e.Request.Path] && e.Pairing == api.PairingUnpairedRequest:
			delete(wantRequests, e.Request.Path)
		case wantResponses[e.Response.StatusCode] && e.Pairing == api.PairingUnpairedResponse:
			delete(wantResponses, e.Response.StatusCode)
		default:
			t.Errorf("unexpected entry: %+v", e)
		}
	}
	if len(wantRequests)+len(wantResponses) != 0 {
		t.Errorf("missing standalone requests %v or responses %v", wantRequests, wantResponses)
	}
}

// A request that is merely slow on a still-open capture stream (a long-poll,
// a 45s SQL query) is not a hole: gc must leave the connection paired, so
// the slow response still lands on its own request and later pairs too.
func TestHTTPSlowResponseOnLiveStreamStaysPaired(t *testing.T) {
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40001, 80)
	key := connKey(rNet, rTr)
	p.addPairingStream(key, true)
	defer p.removePairingStream(key, true)
	p.consumeHTTP(rNet, rTr, strings.NewReader("GET /slow HTTP/1.1\r\nHost: x\r\n\r\n"+
		"GET /next HTTP/1.1\r\nHost: x\r\n\r\n"))
	p.mu.Lock()
	p.conns[key].reqs[0].ts = time.Now().Add(-time.Minute) // past the 30s dead-stream cutoff
	p.mu.Unlock()
	p.gc()
	p.consumeHTTP(sNet, sTr, strings.NewReader("HTTP/1.1 504 Gateway Timeout\r\nContent-Length: 0\r\n\r\n"+
		"HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))

	want := map[string]int{"/slow": 504, "/next": 200}
	for _, e := range drain(s) {
		if e.Pairing != "" || want[e.Request.Path] != e.Response.StatusCode {
			t.Errorf("entry %s -> %d (pairing %q %q), want %v", e.Request.Path, e.Response.StatusCode, e.Pairing, e.PairingReason, want)
		}
		delete(want, e.Request.Path)
	}
	if len(want) != 0 {
		t.Errorf("missing paired entries %v", want)
	}
}

// Requests without responses must stay within each map's cap before GC runs.
func TestMaxPendingCapEvicts(t *testing.T) {
	tests := []struct {
		name    string
		port    int
		request func(t *testing.T, c *connID, id int) []byte
		pending func(*pipeline) int
	}{
		{
			name: "mongodb", port: mongoPort,
			request: func(_ *testing.T, _ *connID, id int) []byte {
				return opMsgMsg(int32(id), 0, bsonDoc(bsonStrElem("find", "users")))
			},
			pending: func(p *pipeline) int { return len(p.mongo) },
		},
		{
			name: "kafka", port: kafkaPort,
			request: func(_ *testing.T, _ *connID, id int) []byte {
				return kafkaFrame(append(kafkaReqHeaderBytes(0, 7, int32(id), "producer-1"), kafkaProduceReqBody("orders")...))
			},
			pending: func(p *pipeline) int { return len(p.kafka) },
		},
		{
			name: "dns", port: dnsPort,
			request: func(t *testing.T, _ *connID, id int) []byte {
				query := dnsWire(t, &layers.DNS{ID: uint16(id), RD: true, Questions: []layers.DNSQuestion{
					{Name: []byte("a.local"), Type: layers.DNSTypeA, Class: layers.DNSClassIN},
				}})
				return dnsTCPFrame(query)
			},
			pending: func(p *pipeline) int { return len(p.dns) },
		},
		{
			name: "http", port: 80,
			request: func(_ *testing.T, c *connID, id int) []byte {
				c.srcPort += id
				return []byte("GET /health HTTP/1.1\r\nHost: x\r\n\r\n")
			},
			pending: func(p *pipeline) int { return len(p.conns) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSink("", "", "n", discardLogger())
			p := newPipeline(s, "n", "1.2.3.4", discardLogger())
			p.maxPending = 4
			for id := 1; id <= 20; id++ {
				c := connID{srcIP: "10.0.0.1", dstIP: "10.0.0.2", srcPort: 40000, dstPort: tt.port}
				req := tt.request(t, &c, id)
				p.consumeStreamID(c, bytes.NewReader(req))
				if got, want := tt.pending(p), min(id, p.maxPending); got != want {
					t.Fatalf("after %d requests, pending = %d, want %d", id, got, want)
				}
			}
		})
	}
}

// DIS-14: one simple Query holding three statements gets three
// CommandCompletes but has one request slot. They must coalesce into one
// response at ReadyForQuery, leaving the next request correctly paired.
func TestPostgresMultiStatementSimpleQuery(t *testing.T) {
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40011, pgPort)

	var req []byte
	req = append(req, pgStartup()...)
	req = append(req, pgMsg('Q', []byte("BEGIN; UPDATE t SET x=1; COMMIT\x00"))...)
	req = append(req, pgMsg('Q', []byte("SELECT 1\x00"))...)

	var resp []byte
	resp = append(resp, pgMsg('C', []byte("BEGIN\x00"))...)
	resp = append(resp, pgMsg('C', []byte("UPDATE 3\x00"))...)
	resp = append(resp, pgMsg('C', []byte("COMMIT\x00"))...)
	resp = append(resp, pgMsg('Z', []byte("I"))...)
	resp = append(resp, pgMsg('D', []byte{0, 1})...)
	resp = append(resp, pgMsg('C', []byte("SELECT 1\x00"))...)
	resp = append(resp, pgMsg('Z', []byte("I"))...)

	p.consumePostgres(rNet, rTr, strings.NewReader(string(req)), true)
	p.consumePostgres(sNet, sTr, strings.NewReader(string(resp)), false)

	got := drain(s)
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(got), got)
	}
	if got[0].Response.Postgres == nil || got[0].Response.Postgres.Tag != "BEGIN; UPDATE 3; COMMIT" {
		t.Errorf("multi-statement response = %+v, want coalesced tags", got[0].Response)
	}
	if got[1].Request.Query != "SELECT 1" || got[1].Response.Summary != "SELECT 1 (1 rows)" {
		t.Errorf("following pair = %q -> %q, want SELECT 1 paired with its own result",
			got[1].Request.Query, got[1].Response.Summary)
	}
}

// A failing statement aborts the rest of the simple query: the coalesced
// response is an error.
func TestPostgresMultiStatementError(t *testing.T) {
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40012, pgPort)

	req := append(pgStartup(), pgMsg('Q', []byte("SELECT 1; SELEC 2\x00"))...)
	var resp []byte
	resp = append(resp, pgMsg('C', []byte("SELECT 1\x00"))...)
	resp = append(resp, pgMsg('E', []byte("SERROR\x00C42601\x00Msyntax error\x00\x00"))...)
	resp = append(resp, pgMsg('Z', []byte("I"))...)

	p.consumePostgres(rNet, rTr, strings.NewReader(string(req)), true)
	p.consumePostgres(sNet, sTr, strings.NewReader(string(resp)), false)

	got := drain(s)
	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1", len(got))
	}
	if got[0].Status != "error" || got[0].Response.Postgres.Error == nil {
		t.Errorf("entry = status %q, pg %+v; want an error carrying the ErrorResponse", got[0].Status, got[0].Response.Postgres)
	}
}

// Each Execute gets its own result, and a PortalSuspended ('s') answers an
// Execute that hit its row limit.
func TestPostgresExtendedPortalSuspended(t *testing.T) {
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40013, pgPort)

	var req []byte
	req = append(req, pgStartup()...)
	req = append(req, pgMsg('P', []byte("\x00SELECT * FROM big\x00\x00\x00"))...)
	req = append(req, pgMsg('B', pgBindPayload("", "", nil))...)
	req = append(req, pgMsg('E', []byte("\x00\x00\x00\x00\x02"))...) // maxRows 2
	req = append(req, pgMsg('E', []byte("\x00\x00\x00\x00\x00"))...)
	req = append(req, pgMsg('S', nil)...)

	var resp []byte
	resp = append(resp, pgMsg('1', nil)...)
	resp = append(resp, pgMsg('2', nil)...)
	resp = append(resp, pgMsg('D', []byte{0, 1})...)
	resp = append(resp, pgMsg('D', []byte{0, 1})...)
	resp = append(resp, pgMsg('s', nil)...)
	resp = append(resp, pgMsg('D', []byte{0, 1})...)
	resp = append(resp, pgMsg('C', []byte("SELECT 1\x00"))...)
	resp = append(resp, pgMsg('Z', []byte("I"))...)

	p.consumePostgres(rNet, rTr, strings.NewReader(string(req)), true)
	p.consumePostgres(sNet, sTr, strings.NewReader(string(resp)), false)

	got := drain(s)
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	if got[0].Response.Summary != "portal suspended (2 rows)" || got[1].Response.Summary != "SELECT 1 (1 rows)" {
		t.Errorf("responses = %q, %q", got[0].Response.Summary, got[1].Response.Summary)
	}
}

// DIS-13: COM_STMT_PREPARE_OK is followed by param and column definition
// blocks (closed by an EOF on legacy servers). They must be consumed with the
// reply, not read as fresh responses that pop the following requests.
func TestMySQLStmtPrepareKeepsPairing(t *testing.T) {
	for _, legacyEOF := range []bool{false, true} {
		s := newSink("", "", "n", discardLogger())
		p := newPipeline(s, "n", "1.2.3.4", discardLogger())
		rNet, rTr, sNet, sTr := flows(40410, mysqlPort)

		var req []byte
		req = append(req, mysqlPacket(0, append([]byte{comStmtPrepare}, "SELECT a, b FROM t WHERE id = ?"...))...)
		req = append(req, comQueryPacket("UPDATE t SET x=1")...)

		eof := mysqlPacket(0, []byte{0xfe, 0x00, 0x00, 0x02, 0x00})
		var resp []byte
		// PREPARE_OK: stmt 1, 2 columns, 1 param, filler, 0 warnings.
		resp = append(resp, mysqlPacket(1, []byte{0x00, 1, 0, 0, 0, 2, 0, 1, 0, 0, 0, 0})...)
		resp = append(resp, mysqlPacket(2, []byte{0x03, 'd', 'e', 'f', 0x01})...) // param def
		if legacyEOF {
			resp = append(resp, eof...)
		}
		resp = append(resp, mysqlPacket(3, []byte{0x03, 'd', 'e', 'f', 0x01})...) // col a
		resp = append(resp, mysqlPacket(4, []byte{0x03, 'd', 'e', 'f', 0x02})...) // col b
		if legacyEOF {
			resp = append(resp, eof...)
		}
		// OK for the UPDATE: 3 affected rows.
		resp = append(resp, mysqlPacket(1, []byte{0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x00})...)

		p.consumeStream(rNet, rTr, strings.NewReader(string(req)))
		p.consumeStream(sNet, sTr, strings.NewReader(string(resp)))

		got := drain(s)
		if len(got) != 2 {
			t.Fatalf("legacyEOF=%v: got %d entries, want 2: %+v", legacyEOF, len(got), got)
		}
		if got[0].Response.Summary != "PREPARED (1 params, 2 columns)" {
			t.Errorf("legacyEOF=%v: prepare response = %q", legacyEOF, got[0].Response.Summary)
		}
		if got[1].Request.Query != "UPDATE t SET x=1" || got[1].Response.RowCount != 3 {
			t.Errorf("legacyEOF=%v: following pair = %q -> %+v, want the UPDATE paired with its OK",
				legacyEOF, got[1].Request.Query, got[1].Response)
		}
	}
}
