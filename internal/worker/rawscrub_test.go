package worker

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/pablocolson/k8shark/pkg/api"
)

// scrubbed runs fn over a copy of in and checks the result kept its length.
func scrubbed(t *testing.T, fn rawScrubber, in []byte) []byte {
	t.Helper()
	out := append([]byte(nil), in...)
	fn(out)
	if len(out) != len(in) {
		t.Fatalf("scrubber changed length %d -> %d", len(in), len(out))
	}
	return out
}

func assertMasked(t *testing.T, out []byte, secrets []string, keep []string) {
	t.Helper()
	for _, s := range secrets {
		if bytes.Contains(out, []byte(s)) {
			t.Errorf("secret %q still present in %q", s, out)
		}
	}
	for _, k := range keep {
		if !bytes.Contains(out, []byte(k)) {
			t.Errorf("non-sensitive %q was masked: %q", k, out)
		}
	}
}

func TestScrubHTTPRaw(t *testing.T) {
	in := []byte("POST /login?user=alice&api_key=sk-secret&next=/home HTTP/1.1\r\n" +
		"Host: svc\r\n" +
		"Authorization: Bearer tok-123\r\n" +
		"cookie: session=deadbeef\r\n" +
		"Referer: http://x/?token=ref-tok\r\n" +
		"Content-Type: application/x-www-form-urlencoded\r\n\r\n" +
		"username=bob&password=hunter2\r\n" +
		"GET / HTTP/1.1\r\nX-Api-Key: k-42\r\nAuthorization: Bas") // keep-alive + cut mid-value
	out := scrubbed(t, scrubHTTPRaw, in)
	assertMasked(t, out,
		[]string{"sk-secret", "tok-123", "deadbeef", "ref-tok", "hunter2", "k-42"},
		[]string{"user=alice", "next=/home", "Host: svc", "Authorization: ", "username=bob", "api_key=", "password="})
	if !bytes.HasSuffix(out, []byte("Authorization: ***")) {
		t.Errorf("credential cut by the sample end not masked: %q", out[len(out)-20:])
	}
}

func TestScrubHTTPRawEscapedParameterNames(t *testing.T) {
	in := []byte("POST /?%74oken=sample&q+name=keep HTTP/1.1\r\n" +
		"Content-Type: application/x-www-form-urlencoded\r\n\r\n" +
		"pass%77ord=form&odd%Z!=unknown&ordinary=visible")
	want := "POST /?%74oken=******&q+name=keep HTTP/1.1\r\n" +
		"Content-Type: application/x-www-form-urlencoded\r\n\r\n" +
		"pass%77ord=****&odd%Z!=*******&ordinary=visible"
	if got := string(scrubbed(t, scrubHTTPRaw, in)); got != want {
		t.Errorf("scrubbed sample = %q, want %q", got, want)
	}
}

func TestScrubRESPRaw(t *testing.T) {
	in := []byte("*2\r\n$4\r\nAUTH\r\n$7\r\nhunter2\r\n" +
		"*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$5\r\nvalue\r\n" +
		"*4\r\n$6\r\nCONFIG\r\n$3\r\nSET\r\n$11\r\nrequirepass\r\n$6\r\nnewpw1\r\n" +
		"*5\r\n$5\r\nHELLO\r\n$1\r\n3\r\n$4\r\nAUTH\r\n$4\r\nuser\r\n$6\r\npass42\r\n" +
		"AUTH inlinepw\r\n" +
		"*2\r\n$4\r\nAUTH\r\n$9\r\ncutpas") // cut mid-argument
	out := scrubbed(t, scrubRESPRaw, in)
	assertMasked(t, out, []string{"hunter2", "newpw1", "pass42", "user\r\n", "inlinepw", "cutpas"},
		[]string{"SET", "value", "requirepass", "HELLO", "AUTH"})

	// CONFIG GET reply (server direction) exposes the password as a pair.
	reply := []byte("*2\r\n$11\r\nrequirepass\r\n$6\r\ns3cr3t\r\n+OK\r\n")
	assertMasked(t, scrubbed(t, scrubRESPRaw, reply), []string{"s3cr3t"}, []string{"requirepass", "+OK"})
}

func scrubPGMsg(typ byte, body []byte) []byte {
	b := []byte{typ, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(b[1:], uint32(4+len(body)))
	return append(b, body...)
}

func TestScrubPostgresRaw(t *testing.T) {
	startup := []byte{0, 0, 0, 0, 0, 3, 0, 0}
	startup = append(startup, "user\x00app\x00\x00"...)
	binary.BigEndian.PutUint32(startup, uint32(len(startup)))

	var bind []byte
	bind = append(bind, "\x00\x00"...)          // portal, stmt
	bind = append(bind, 0, 0)                   // 0 format codes
	bind = append(bind, 0, 2)                   // 2 params
	bind = append(bind, 0, 0, 0, 7)             // len 7
	bind = append(bind, "s3cret!"...)           //
	bind = append(bind, 0xff, 0xff, 0xff, 0xff) // NULL
	bind = append(bind, 0, 0)                   // result formats

	in := append(append(append(append([]byte(nil), startup...),
		scrubPGMsg('p', []byte("pgpassword\x00"))...),
		scrubPGMsg('Q', []byte("select 1\x00"))...),
		scrubPGMsg('B', bind)...)

	out := scrubbed(t, func(b []byte) { scrubPostgresRaw(b, true, false) }, in)
	assertMasked(t, out, []string{"pgpassword"}, []string{"user\x00app", "select 1", "s3cret!"})

	out = scrubbed(t, func(b []byte) { scrubPostgresRaw(b, true, true) }, in)
	assertMasked(t, out, []string{"pgpassword", "s3cret!"}, []string{"select 1"})
	if !bytes.Contains(out, []byte{0xff, 0xff, 0xff, 0xff}) {
		t.Error("NULL param length prefix was masked: framing broken")
	}
}

func TestScrubAMQPRaw(t *testing.T) {
	var m []byte
	m = append(m, 0, 10, 0, 11) // Connection.Start-Ok
	m = append(m, 0, 0, 0, 0)   // empty client-properties table
	m = append(m, 5)            // mechanism
	m = append(m, "PLAIN"...)
	resp := "\x00guest\x00amqp-pw"
	m = binary.BigEndian.AppendUint32(m, uint32(len(resp)))
	m = append(m, resp...)
	m = append(m, 5)
	m = append(m, "en_US"...)
	frame := []byte{amqpFrameMethod, 0, 0}
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(m)))
	frame = append(append(frame, m...), amqpFrameEnd)
	in := append([]byte("AMQP\x00\x00\x09\x01"), frame...)
	out := scrubbed(t, scrubAMQPRaw, in)
	assertMasked(t, out, []string{"amqp-pw", "guest"}, []string{"PLAIN", "en_US", "AMQP"})
}

func TestScrubMySQLRaw(t *testing.T) {
	body := make([]byte, 32)
	body = append(body, "root\x00"...)
	body = append(body, 9)
	body = append(body, "clearpass"...)
	pkt := []byte{byte(len(body)), 0, 0, 1}
	pkt = append(pkt, body...)
	cmd := []byte{9, 0, 0, 0, 3}
	cmd = append(cmd, "SELECT 1"...)
	out := scrubbed(t, scrubMySQLRaw, append(pkt, cmd...))
	assertMasked(t, out, []string{"clearpass"}, []string{"root", "SELECT 1"})
}

func TestScrubKafkaAndMongoRaw(t *testing.T) {
	var k []byte
	k = append(k, 0, 36, 0, 1, 0, 0, 0, 7) // SaslAuthenticate v1, corr 7
	k = append(k, 0, 3)
	k = append(k, "cli"...)
	k = append(k, "\x00user\x00kafka-pw"...)
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(k)))
	out := scrubbed(t, scrubKafkaRaw, append(frame, k...))
	assertMasked(t, out, []string{"kafka-pw"}, []string{"cli"})

	body := []byte("\x00\x00\x00\x00\x00....saslStart\x00....payload:\x00user\x00mongo-pw")
	msg := binary.LittleEndian.AppendUint32(nil, uint32(16+len(body)))
	msg = append(msg, make([]byte, 8)...)
	msg = binary.LittleEndian.AppendUint32(msg, 2013)
	assertMasked(t, scrubbed(t, scrubMongoRaw, append(msg, body...)), []string{"mongo-pw", "saslStart"}, nil)
}

// End to end: the Raw view of a dissected HTTP request no longer carries the
// Authorization value, while redaction off still keeps the bytes verbatim.
func TestHTTPRawViewRedacted(t *testing.T) {
	for _, redact := range []bool{true, false} {
		s := newSink("", "", "n", discardLogger())
		p := newPipeline(s, "n", "1.2.3.4", discardLogger())
		p.redactHeaders = redact
		cNet, cTr, sNet, sTr := flows(40002, 80)
		p.consumeHTTP(cNet, cTr, strings.NewReader("GET /?token=qtok HTTP/1.1\r\nHost: a\r\nAuthorization: Bearer xyz\r\n\r\n"))
		p.consumeHTTP(sNet, sTr, strings.NewReader("HTTP/1.1 200 OK\r\nSet-Cookie: sid=abc\r\nContent-Length: 0\r\n\r\n"))
		got := drain(s)
		if len(got) != 1 || got[0].Request.Raw == nil || got[0].Response.Raw == nil {
			t.Fatalf("redact=%v: got %d entries / missing raw", redact, len(got))
		}
		req, resp := string(got[0].Request.Raw.Data), string(got[0].Response.Raw.Data)
		leaked := strings.Contains(req, "Bearer xyz") || strings.Contains(req, "qtok") || strings.Contains(resp, "sid=abc")
		if leaked == redact {
			t.Errorf("redact=%v: request raw %q, response raw %q", redact, req, resp)
		}
	}
}

// End to end through consumeRedis, alongside TestConsumeRedisRedactsAuth.
func TestRedisRawViewRedacted(t *testing.T) {
	s := newSink("", "", "n", discardLogger())
	p := newPipeline(s, "n", "1.2.3.4", discardLogger())
	p.redactHeaders = true
	rNet, rTr, sNet, sTr := flows(40003, redisPort)
	p.consumeRedis(rNet, rTr, strings.NewReader("*2\r\n$4\r\nAUTH\r\n$7\r\nhunter2\r\n"), true, api.ProtocolRedis)
	p.consumeRedis(sNet, sTr, strings.NewReader("+OK\r\n"), false, api.ProtocolRedis)
	got := drain(s)
	if len(got) != 1 || got[0].Request.Raw == nil {
		t.Fatalf("got %d entries / missing raw", len(got))
	}
	if raw := string(got[0].Request.Raw.Data); strings.Contains(raw, "hunter2") || !strings.Contains(raw, "AUTH") {
		t.Errorf("request raw = %q, want AUTH kept and the password masked", raw)
	}
}

// Scrubbers run on attacker-controlled bytes: never panic, never resize.
func FuzzRawScrubbers(f *testing.F) {
	f.Add([]byte("*2\r\n$4\r\nAUTH\r\n$7\r\nhunter2\r\n"))
	f.Add([]byte("GET /?token=x HTTP/1.1\r\nAuthorization: y\r\n"))
	f.Add([]byte("GET /?%74oken=x&field%=y&field+name=z HTTP/1.1\r\n"))
	f.Add([]byte{0, 0, 0, 8, 0, 3, 0, 0, 'p', 0, 0, 0, 9, 'x'})
	f.Add([]byte("AMQP\x00\x00\x09\x01\x01\x00\x00\x00\x00\x00\x04\x00\x0a\x00\x0b"))
	scrubbers := []rawScrubber{scrubHTTPRaw, scrubRESPRaw, scrubAMQPRaw, scrubMySQLRaw, scrubMongoRaw, scrubKafkaRaw,
		func(b []byte) { scrubPostgresRaw(b, true, true) }}
	f.Fuzz(func(t *testing.T, in []byte) {
		for _, fn := range scrubbers {
			out := append([]byte(nil), in...)
			fn(out)
			if len(out) != len(in) {
				t.Fatalf("length changed")
			}
		}
	})
}
