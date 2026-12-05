package worker

import (
	"bytes"
	"testing"

	"github.com/pablocolson/k8shark/pkg/api"
)

func pgExchange(t *testing.T, req, resp []byte) []*api.Entry {
	t.Helper()
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40014, pgPort)
	p.consumePostgres(rNet, rTr, bytes.NewReader(req), true)
	p.consumePostgres(sNet, sTr, bytes.NewReader(resp), false)
	return drain(s)
}

func TestPostgresInterleavedNamedPortals(t *testing.T) {
	req := bytes.Join([][]byte{
		pgMsg('P', []byte("first\x00SELECT $1::int\x00\x00\x00")),
		pgMsg('B', pgBindPayload("one", "first", []string{"42"})),
		pgMsg('P', []byte("second\x00SELECT $1::text\x00\x00\x00")),
		pgMsg('B', pgBindPayload("two", "second", []string{"blue"})),
		pgMsg('E', []byte("one\x00\x00\x00\x00\x00")),
		pgMsg('E', []byte("two\x00\x00\x00\x00\x00")),
		pgMsg('S', nil),
	}, nil)
	resp := bytes.Join([][]byte{
		pgMsg('1', nil), pgMsg('2', nil), pgMsg('1', nil), pgMsg('2', nil),
		pgMsg('C', []byte("SELECT 1\x00")), pgMsg('C', []byte("SELECT 1\x00")), pgMsg('Z', []byte("I")),
	}, nil)
	got := pgExchange(t, req, resp)
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	for i, want := range []struct{ query, stmt, portal, param string }{
		{"SELECT $1::int", "first", "one", "42"},
		{"SELECT $1::text", "second", "two", "blue"},
	} {
		r := got[i].Request
		d := r.Postgres
		if r.Query != want.query || d == nil || d.StatementName != want.stmt || d.Portal != want.portal ||
			len(d.Params) != 1 || d.Params[0] != want.param {
			t.Errorf("entry %d: query %q, detail %+v; want %+v", i, r.Query, d, want)
		}
	}
}

func TestPostgresFailedBindDiscardsUntilSync(t *testing.T) {
	req := bytes.Join([][]byte{
		pgMsg('B', pgBindPayload("bad", "missing", nil)),
		pgMsg('E', []byte("bad\x00\x00\x00\x00\x00")),
		pgMsg('E', []byte("discarded\x00\x00\x00\x00\x00")),
		pgMsg('S', nil),
		pgMsg('Q', []byte("UPDATE t SET x=1\x00")),
	}, nil)
	resp := bytes.Join([][]byte{
		pgMsg('E', []byte("SERROR\x00C26000\x00Mprepared statement does not exist\x00\x00")),
		pgMsg('Z', []byte("I")),
		pgMsg('C', []byte("UPDATE 3\x00")), pgMsg('Z', []byte("I")),
	}, nil)
	got := pgExchange(t, req, resp)
	if len(got) != 4 {
		t.Fatalf("got %d entries, want Bind error, two skipped Executes and the UPDATE", len(got))
	}
	if e := got[0]; e.Status != "error" || e.Response.Postgres.Error.Code != "26000" || e.Response.Postgres.TxStatus != "I" {
		t.Errorf("Bind result: %+v", e)
	}
	for i, portal := range []string{"bad", "discarded"} {
		e := got[i+1]
		if e.Pairing != api.PairingUnpairedRequest || e.Request.Postgres.Portal != portal {
			t.Errorf("skipped Execute %d: %+v", i, e)
		}
	}
	if e := got[3]; e.Request.Query != "UPDATE t SET x=1" || e.Response.Summary != "UPDATE 3" {
		t.Errorf("UPDATE result: %+v", e)
	}
}

func TestPostgresCurrentTransactionCycle(t *testing.T) {
	req := bytes.Join([][]byte{
		pgMsg('Q', []byte("BEGIN\x00")),
		pgMsg('P', []byte("\x00SELECT 1/0\x00\x00\x00")),
		pgMsg('B', pgBindPayload("", "", nil)),
		pgMsg('E', []byte("\x00\x00\x00\x00\x00")), pgMsg('S', nil),
		pgMsg('Q', []byte("COMMIT\x00")),
	}, nil)
	resp := bytes.Join([][]byte{
		pgMsg('C', []byte("BEGIN\x00")), pgMsg('Z', []byte("T")),
		pgMsg('1', nil), pgMsg('2', nil),
		pgMsg('E', []byte("SERROR\x00C22012\x00Mdivision by zero\x00\x00")), pgMsg('Z', []byte("E")),
		pgMsg('C', []byte("ROLLBACK\x00")), pgMsg('Z', []byte("I")), // COMMIT of a failed tx rolls back
	}, nil)
	got := pgExchange(t, req, resp)
	if len(got) != 3 {
		t.Fatalf("got %d entries, want 3", len(got))
	}
	for i, want := range []string{"T", "E", "I"} {
		if d := got[i].Response.Postgres; d == nil || d.TxStatus != want {
			t.Errorf("entry %d: tx detail %+v, want %s", i, d, want)
		}
	}
}

func TestPostgresPortalAcrossSyncThenClose(t *testing.T) {
	execute := pgMsg('E', []byte("page\x00\x00\x00\x00\x01"))
	req := bytes.Join([][]byte{
		pgMsg('Q', []byte("BEGIN\x00")),
		pgMsg('P', []byte("s\x00SELECT $1::int\x00\x00\x00")),
		pgMsg('B', pgBindPayload("page", "s", []string{"42"})),
		execute, pgMsg('S', nil), execute, pgMsg('S', nil),
		pgMsg('C', []byte("Ppage\x00")), execute, pgMsg('S', nil),
	}, nil)
	row := pgMsg('D', []byte{0, 1, 0, 0, 0, 2, '4', '2'})
	resp := bytes.Join([][]byte{
		pgMsg('C', []byte("BEGIN\x00")), pgMsg('Z', []byte("T")),
		pgMsg('1', nil), pgMsg('2', nil),
		row, pgMsg('s', nil), pgMsg('Z', []byte("T")), pgMsg('C', []byte("SELECT 1\x00")), pgMsg('Z', []byte("T")),
		pgMsg('3', nil), pgMsg('E', []byte("SERROR\x00C34000\x00Mportal does not exist\x00\x00")), pgMsg('Z', []byte("E")),
	}, nil)
	got := pgExchange(t, req, resp)
	if len(got) != 4 {
		t.Fatalf("got %d entries, want BEGIN and three Executes", len(got))
	}
	for _, e := range got[1:3] {
		if d := e.Request.Postgres; e.Status != "success" || d.Portal != "page" || len(d.Params) != 1 || d.Params[0] != "42" {
			t.Errorf("portal did not survive Sync in the open transaction: %+v", e)
		}
	}
	if e := got[3]; e.Status != "error" || e.Request.Postgres.Portal != "page" ||
		e.Request.Query != "" || len(e.Request.Postgres.Params) != 0 || e.Response.Postgres.Error.Code != "34000" {
		t.Errorf("closed portal retained its old binding: %+v", e)
	}
}

func TestPostgresSyncErrorDoesNotDiscardNextCycle(t *testing.T) {
	req := bytes.Join([][]byte{
		pgMsg('P', []byte("\x00INSERT INTO t VALUES (1)\x00\x00\x00")), pgMsg('B', pgBindPayload("", "", nil)),
		pgMsg('E', []byte("\x00\x00\x00\x00\x00")), pgMsg('S', nil), pgMsg('Q', []byte("SELECT 1\x00")),
	}, nil)
	resp := bytes.Join([][]byte{
		pgMsg('1', nil), pgMsg('2', nil), pgMsg('C', []byte("INSERT 0 1\x00")),
		pgMsg('E', []byte("SERROR\x00C23503\x00Mdeferred constraint failed\x00\x00")), pgMsg('Z', []byte("I")),
		pgMsg('C', []byte("SELECT 1\x00")), pgMsg('Z', []byte("I")),
	}, nil)
	got := pgExchange(t, req, resp)
	if len(got) != 3 {
		t.Fatalf("got %d entries, want Execute, failed Sync and SELECT", len(got))
	}
	if e := got[1]; e.Request.Postgres == nil || e.Request.Postgres.Operation != "SYNC" ||
		e.Response.Postgres == nil || e.Response.Postgres.Error == nil || e.Response.Postgres.Error.Code != "23503" {
		t.Errorf("deferred constraint error did not attach to Sync: %+v", e)
	}
	if e := got[2]; e.Request.Query != "SELECT 1" || e.Response.Summary != "SELECT 1" {
		t.Errorf("Sync error stole a later result: %+v", e)
	}
}

func TestPostgresStatementCapKeepsNextRequestAndLateError(t *testing.T) {
	req := bytes.Join([][]byte{
		pgMsg('Q', []byte(string(bytes.Repeat([]byte("UPDATE t SET x=1; "), 257))+"SELECT 1/0\x00")),
		pgMsg('Q', []byte("SELECT 7\x00")),
	}, nil)
	resp := bytes.Repeat(pgMsg('C', []byte("UPDATE 3\x00")), 257)
	resp = append(resp, pgMsg('E', []byte("SERROR\x00C22012\x00Mdivision by zero\x00\x00"))...)
	resp = append(resp, pgMsg('Z', []byte("I"))...)
	resp = append(resp, pgMsg('D', []byte{0, 1, 0, 0, 0, 1, '7'})...)
	resp = append(resp, pgMsg('C', []byte("SELECT 1\x00"))...)
	resp = append(resp, pgMsg('Z', []byte("I"))...)
	got := pgExchange(t, req, resp)
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	if e := got[0]; e.Status != "error" || e.Response.Postgres.Error == nil || e.Response.Postgres.Error.Code != "22012" {
		t.Errorf("batch lost its terminal error: %+v", e)
	}
	if d := got[0].Response.Postgres; d.ResultCount != 258 || len(d.Results) != 256 ||
		d.RowsAffected != 771 || d.Results[0].Tag != "UPDATE 3" || d.Results[0].RowsAffected != 3 ||
		got[0].Response.RowCount != 0 {
		t.Errorf("batch did not cap display while counting all affected rows: %+v", d)
	}
	if e := got[1]; e.Request.Query != "SELECT 7" || e.Response.RowCount != 1 || e.Response.Postgres.Tag != "SELECT 1" {
		t.Errorf("second query did not get its own result: %+v", e)
	}
}
