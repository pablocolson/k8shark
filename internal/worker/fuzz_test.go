package worker

// TST-3: the dissectors consume arbitrary bytes off the wire (RESP is
// recursive, AMQP/Postgres are length-framed, HTTP is sniffed) — a panic in
// any of them takes down the node's whole capture. These fuzz targets assert
// "never panics on hostile input"; their seed corpora (the real protocol bytes
// the unit tests already use) run on every `go test`, and `go test -fuzz`
// (see `make fuzz`) explores further. Each iteration uses a fresh sink whose
// emit() is non-blocking, so a pathological input that produces a flood of
// entries can't deadlock the target.

import (
	"bytes"
	"net"
	"testing"

	"github.com/google/gopacket/layers"
)

// fuzzPipeline builds a throwaway sink+pipeline for one fuzz iteration.
func fuzzPipeline() (*pipeline, *sink) {
	s := newSink("", "", "n", discardLogger())
	return newPipeline(s, "n", "1.2.3.4", discardLogger()), s
}

func FuzzConsumeRedis(f *testing.F) {
	f.Add([]byte("*1\r\n$4\r\nPING\r\n"), []byte("+PONG\r\n"))
	f.Add([]byte("*3\r\n$3\r\nSET\r\n$3\r\nfoo\r\n$3\r\nbar\r\n"), []byte("+OK\r\n"))
	f.Add([]byte("GET x\r\nGET y\r\nGET z\r\n"), []byte("$5\r\nvalue\r\n-MOVED 0 :6380\r\n*-1\r\n"))
	f.Add([]byte("SUBSCRIBE a b\r\n"), []byte(">3\r\n$9\r\nsubscribe\r\n$1\r\na\r\n:1\r\n>3\r\n$9\r\nsubscribe\r\n$1\r\nb\r\n:2\r\n"))
	f.Fuzz(func(t *testing.T, request, response []byte) {
		fuzzTCPExchange(redisPort, request, response)
	})
}

func FuzzConsumePostgres(f *testing.F) {
	query := pgMsg('Q', []byte("SELECT 1\x00"))
	f.Add(append(pgStartup(), query...), append(pgMsg('C', []byte("SELECT 1\x00")), pgMsg('Z', []byte("I"))...))
	f.Add(bytes.Join([][]byte{
		pgMsg('P', []byte("s\x00SELECT $1::int\x00\x00\x00")),
		pgMsg('B', pgBindPayload("p", "s", []string{"1"})), pgMsg('E', []byte("p\x00\x00\x00\x00\x00")),
		pgMsg('S', nil),
	}, nil), bytes.Join([][]byte{
		pgMsg('1', nil), pgMsg('2', nil), pgMsg('D', []byte{0, 1, 0, 0, 0, 1, '1'}),
		pgMsg('C', []byte("SELECT 1\x00")), pgMsg('Z', []byte("T")),
	}, nil))
	f.Add(query, pgMsg('E', []byte("SERROR\x00C42P01\x00Mboom\x00\x00")))
	f.Fuzz(func(t *testing.T, request, response []byte) {
		p, s := fuzzPipeline()
		rNet, rTr, sNet, sTr := flows(40001, pgPort)
		key := connIDFromFlows(rNet, rTr).key()
		p.addPairingStream(key, true)
		p.consumePostgres(rNet, rTr, bytes.NewReader(request), true)
		p.consumePostgres(sNet, sTr, bytes.NewReader(response), false)
		drain(s)
	})
}

func FuzzConsumeMemcached(f *testing.F) {
	f.Add([]byte("gets a b\r\n"), []byte("VALUE a 0 5 10\r\nvalue\r\nEND\r\n"))
	f.Add([]byte("set a 0 0 5 noreply\r\nvalue\r\nget b\r\n"), []byte("END\r\n"))
	f.Add([]byte("cas a 0 0 1 4\r\nx\r\ndelete b\r\n"), []byte("EXISTS\r\nSERVER_ERROR failure\r\n"))
	f.Add([]byte("\x80\x00"), []byte("\x81\x00"))
	f.Fuzz(func(t *testing.T, request, response []byte) {
		fuzzTCPExchange(memcachedPort, request, response)
	})
}

func FuzzConsumeAMQP(f *testing.F) {
	f.Add(amqpFrame(amqpFrameMethod, 1, amqpMethod(amqpClassQueue, 10,
		append(appendU16(nil, 0), amqpShortStrBytes("q")...))))
	f.Add(amqpFrame(amqpFrameHeader, 1, []byte{0, 0, 0, 0, 0, 0, 0, 5, 0, 0}))
	f.Add(amqpFrame(amqpFrameBody, 1, []byte("hello")))
	f.Fuzz(func(t *testing.T, data []byte) {
		p, s := fuzzPipeline()
		rNet, rTr, _, _ := flows(40002, amqpPort)
		p.consumeAMQP(rNet, rTr, bytes.NewReader(data), true)
		drain(s)
	})
}

// Fuzz both directions of a TCP exchange so responses can reach the same
// parsing and pairing code as replies to an observed request.
func fuzzTCPExchange(port int, request, response []byte) {
	p, s := fuzzPipeline()
	rNet, rTr, sNet, sTr := flows(40004, port)
	p.consumeStream(rNet, rTr, bytes.NewReader(request))
	p.consumeStream(sNet, sTr, bytes.NewReader(response))
	drain(s)
}

func FuzzConsumeMySQL(f *testing.F) {
	f.Add(comQueryPacket("UPDATE t SET x=1"), mysqlPacket(1, []byte{0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x00}))
	errPayload := append([]byte{0xff, 0x7a, 0x04, '#'}, "42S02Table 'shop.nope' doesn't exist"...)
	f.Add(comQueryPacket("SELECT * FROM nope"), mysqlPacket(1, errPayload))
	f.Add(comQueryPacket("CALL report()"), mysqlReplies(
		[]byte{1}, mysqlIDColumn, []byte{1, '7'}, []byte{0xfe, 0, 0, 0x0a, 0, 0, 0}, errPayload,
	))
	f.Add(mysqlPacket(0, []byte{comStmtExecute, 1, 0, 0, 0, 0, 1, 0, 0, 0}), mysqlReplies(
		[]byte{1}, mysqlIDColumn, []byte{0xfe, 0, 0, 2, 0}, []byte{0, 0, 42, 0, 0, 0}, []byte{0xfe, 0, 0, 2, 0},
	))
	f.Fuzz(func(t *testing.T, request, response []byte) {
		fuzzTCPExchange(mysqlPort, request, response)
	})
}

func FuzzConsumeMongo(f *testing.F) {
	f.Add(
		opMsgMsg(100, 0, bsonDoc(bsonStrElem("find", "users"), bsonStrElem("$db", "shop"))),
		opMsgMsg(200, 100, bsonDoc(bsonDblElem("ok", 1.0))),
	)
	f.Add(
		opMsgMsg(101, 0, bsonDoc(bsonStrElem("insert", "carts"), bsonStrElem("$db", "shop"))),
		opMsgMsg(201, 101, bsonDoc(bsonDblElem("ok", 0.0), bsonStrElem("errmsg", "not authorized on shop"))),
	)
	f.Fuzz(func(t *testing.T, request, response []byte) {
		fuzzTCPExchange(mongoPort, request, response)
	})
}

func FuzzConsumeKafka(f *testing.F) {
	req := kafkaFrame(append(kafkaReqHeaderBytes(0, 7, 42, "producer-1"), kafkaProduceReqBody("orders")...))
	f.Add(req, kafkaFrame(kafkaProduceRespPayload(42, "orders", 0)))
	f.Fuzz(func(t *testing.T, request, response []byte) {
		fuzzTCPExchange(kafkaPort, request, response)
	})
}

func FuzzConsumeDNSTCP(f *testing.F) {
	q := layers.DNSQuestion{Name: []byte("a.local"), Type: layers.DNSTypeA, Class: layers.DNSClassIN}
	req := dnsWire(f, &layers.DNS{ID: 21, RD: true, Questions: []layers.DNSQuestion{q}})
	resp := dnsWire(f, &layers.DNS{
		ID: 21, QR: true, ResponseCode: layers.DNSResponseCodeNoErr,
		Questions: []layers.DNSQuestion{q},
		Answers:   []layers.DNSResourceRecord{{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 30, IP: net.IP{1, 2, 3, 4}}},
	})
	f.Add(dnsTCPFrame(req), dnsTCPFrame(resp))
	f.Fuzz(func(t *testing.T, request, response []byte) {
		fuzzTCPExchange(dnsPort, request, response)
	})
}

// FuzzConsumeStream exercises the full port-based dispatch plus the HTTP sniff
// on the default branch (server port 80): arbitrary bytes that don't look like
// any known protocol must degrade cleanly, not panic.
func FuzzConsumeStream(f *testing.F) {
	f.Add([]byte("GET /health HTTP/1.1\r\nHost: x\r\n\r\n"))
	f.Add([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	f.Add([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))
	f.Add([]byte("not a protocol at all"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p, s := fuzzPipeline()
		rNet, rTr, _, _ := flows(40003, 80)
		p.consumeStream(rNet, rTr, bytes.NewReader(data))
		drain(s)
	})
}
