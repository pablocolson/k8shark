package worker

import (
	"bytes"
	"strings"
	"testing"

	"github.com/pablocolson/k8shark/pkg/api"
)

func mysqlExchange(req, resp []byte) []*api.Entry {
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	rNet, rTr, sNet, sTr := flows(40414, mysqlPort)
	p.consumeStream(rNet, rTr, bytes.NewReader(req))
	p.consumeStream(sNet, sTr, bytes.NewReader(resp))
	return drain(s)
}

func mysqlReplies(payloads ...[]byte) []byte {
	var out []byte
	for i, b := range payloads {
		out = append(out, mysqlPacket(byte(i+1), b)...)
	}
	return out
}

// Protocol::ColumnDefinition41 for a LONG column named id.
var mysqlIDColumn = []byte("\x03def\x04shop\x01t\x01t\x02id\x02id\x0c" +
	"\x3f\x00\x0b\x00\x00\x00\x03\x00\x00\x00\x00\x00")

func TestMySQLMultiResultSecondErrorKeepsPairing(t *testing.T) {
	req := append(comQueryPacket("CALL report()"), comQueryPacket("UPDATE t SET x=1")...)
	resp := mysqlReplies(
		[]byte{1}, mysqlIDColumn, []byte{2, '4', '2'},
		[]byte{0xfe, 0, 0, 0x0a, 0, 0, 0}, // OK terminator, SERVER_MORE_RESULTS_EXISTS
		[]byte("\xff\x7a\x04#42S02Table does not exist"),
	)
	resp = append(resp, mysqlReplies([]byte{0, 3, 0, 2, 0, 0, 0})...)
	got := mysqlExchange(req, resp)
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2", len(got))
	}
	if e := got[0]; e.Request.Query != "CALL report()" || e.Status != "error" ||
		e.Response.RowCount != 1 || e.Response.MySQL == nil || e.Response.MySQL.ErrorCode != 1146 {
		t.Errorf("CALL lost the second result: %+v", e)
	}
	if d := got[0].Response.MySQL; d.SQLState != "42S02" || d.ResultState != "error" ||
		d.ResultCount != 2 || d.Results[0].RowsReturned != 1 || d.Results[1].Kind != "error" {
		t.Errorf("CALL result details: %+v", d)
	}
	if e := got[1]; e.Request.Query != "UPDATE t SET x=1" || e.Status != "success" || e.Response.RowCount != 3 {
		t.Errorf("UPDATE did not get its own result: %+v", e)
	}
}

func TestMySQLErrDuringResult(t *testing.T) {
	resp := mysqlReplies(
		[]byte{1}, mysqlIDColumn, []byte{1, '7'},
		[]byte("\xff\x25\x05#70100Query execution was interrupted"),
	)
	got := mysqlExchange(comQueryPacket("SELECT id FROM t"), resp)
	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1", len(got))
	}
	if e := got[0]; e.Status != "error" || e.Response.RowCount != 1 ||
		e.Response.MySQL == nil || e.Response.MySQL.ErrorCode != 1317 || e.Response.MySQL.SQLState != "70100" {
		t.Errorf("interrupted query: %+v", e.Response)
	}
}

func TestMySQLTruncatedResultIsNotSuccess(t *testing.T) {
	resp := mysqlReplies([]byte{1}, mysqlIDColumn, []byte{1, '7'})
	got := mysqlExchange(comQueryPacket("SELECT id FROM t"), resp)
	if len(got) != 1 || got[0].Status != "warning" || got[0].Response.RowCount != 1 ||
		got[0].Response.MySQL.ResultState != "partial" || got[0].Response.MySQL.ErrorCode != 0 ||
		!strings.Contains(got[0].Response.Summary, "Partial capture") {
		t.Fatalf("truncated capture should report the observed row but not success: %+v", got)
	}
}

func TestMySQLLegacyEOFMoreResultsAndZeroRows(t *testing.T) {
	req := append(comQueryPacket("SELECT id FROM t WHERE 0; UPDATE t SET x=1"), comQueryPacket("DELETE FROM t")...)
	resp := mysqlReplies(
		[]byte{1}, mysqlIDColumn, []byte{0xfe, 0, 0, 2, 0}, // legacy column EOF
		[]byte{0xfe, 0, 0, 0x0a, 0}, // zero rows, more results
		[]byte{0, 3, 0, 2, 0, 0, 0}, // affected by UPDATE
	)
	resp = append(resp, mysqlReplies([]byte{0, 5, 0, 2, 0, 0, 0})...)
	got := mysqlExchange(req, resp)
	if len(got) != 2 || got[0].Status != "success" || got[0].Response.RowCount != 0 ||
		got[1].Request.Query != "DELETE FROM t" || got[1].Response.RowCount != 5 {
		t.Fatalf("legacy zero-row result and following command: %+v", got)
	}
	if d := got[0].Response.MySQL; d.ResultState != "complete" || d.ResultCount != 2 ||
		d.RowsReturned != 0 || d.RowsAffected != 3 || len(d.Results[0].Columns) != 1 ||
		d.Results[0].Columns[0] != (api.MySQLColumn{Name: "id", Type: "LONG"}) {
		t.Errorf("legacy result details: %+v", d)
	}
}

func TestMySQLBinaryRowsWithLongOKTerminator(t *testing.T) {
	// COM_STMT_EXECUTE: id=1, flags=0, iteration-count=1.
	req := mysqlPacket(0, []byte{comStmtExecute, 1, 0, 0, 0, 0, 1, 0, 0, 0})
	req = append(req, comQueryPacket("UPDATE t SET x=1")...)
	resp := mysqlReplies(
		[]byte{1}, mysqlIDColumn,
		[]byte{0, 0, 42, 0, 0, 0}, // non-null LONG
		[]byte{0, 4},              // NULL (column zero is bit two)
		[]byte("\xfe\x00\x00\x02\x00\x00\x00extra info"),
	)
	resp = append(resp, mysqlReplies([]byte{0, 3, 0, 2, 0, 0, 0})...)
	got := mysqlExchange(req, resp)
	if len(got) != 2 || got[0].Status != "success" || got[0].Response.RowCount != 2 ||
		got[1].Request.Query != "UPDATE t SET x=1" || got[1].Response.RowCount != 3 {
		t.Fatalf("binary rows and following command: %+v", got)
	}
}

func TestMySQLZeroRowsAfterOKDoesNotConsumeNextCommand(t *testing.T) {
	req := append(comQueryPacket("UPDATE t SET x=1; SELECT id FROM t WHERE 0"), comQueryPacket("DELETE FROM t")...)
	resp := mysqlReplies(
		[]byte{0, 3, 0, 0x0a, 0, 0, 0}, // OK response with another result
		[]byte{1}, mysqlIDColumn,
		[]byte{0xfe, 0, 0, 2, 0, 0, 0}, // modern zero-row result has no column EOF
	)
	resp = append(resp, mysqlReplies([]byte{0, 5, 0, 2, 0, 0, 0})...)
	got := mysqlExchange(req, resp)
	if len(got) != 2 || got[0].Status != "success" || got[1].Request.Query != "DELETE FROM t" ||
		got[1].Response.MySQL == nil || got[1].Response.MySQL.RowsAffected != 5 {
		t.Fatalf("modern zero-row result and following command: %+v", got)
	}
	if d := got[0].Response.MySQL; d == nil || d.ResultCount != 2 || d.Results[0].RowsAffected != 3 ||
		d.Results[1].Kind != "rows" || d.Results[1].RowsReturned != 0 {
		t.Errorf("modern zero-row result was lost: %+v", d)
	}
}

func TestMySQLResultAndColumnPreviewCaps(t *testing.T) {
	req := append(comQueryPacket("CALL report()"), comQueryPacket("SELECT 1")...)
	packets := [][]byte{{65}}
	for range 65 {
		packets = append(packets, mysqlIDColumn)
	}
	packets = append(packets, []byte{0xfe, 0, 0, 0x0a, 0, 0, 0})
	for range 33 {
		packets = append(packets, []byte{0, 1, 0, 0x0a, 0, 0, 0})
	}
	packets = append(packets, []byte("\xff\x7a\x04#42S02Table does not exist"))
	resp := append(mysqlReplies(packets...), mysqlReplies([]byte{0, 0, 0, 2, 0, 0, 0})...)
	got := mysqlExchange(req, resp)
	if len(got) != 2 || got[1].Request.Query != "SELECT 1" || got[1].Status != "success" {
		t.Fatalf("preview limits disrupted framing: %+v", got)
	}
	if d := got[0].Response.MySQL; d == nil || d.ResultCount != 35 || len(d.Results) != 32 ||
		d.Results[0].ColumnCount != 65 || len(d.Results[0].Columns) != 64 || d.RowsAffected != 33 ||
		d.ResultState != "error" || d.SQLState != "42S02" {
		t.Errorf("preview missed the terminal error or counts: %+v", d)
	}
}
