package worker

import (
	"bytes"
	"encoding/binary"
	"strings"

	"github.com/pablocolson/k8shark/pkg/api"
)

// SEC-10: the Raw view tees the first rawCap bytes of each direction BEFORE
// any dissector parses them, so the parsed-level redaction (redactHeaders,
// redactPGParams) never touched them: an `Authorization: Bearer ...`, a RESP
// `AUTH <password>` or a Postgres PasswordMessage was stored, served by
// /api/entry and exported verbatim. A rawScrubber masks those credential
// bytes in the captured sample.
//
// Every scrubber is length-preserving and masks in place with '*': the Raw
// view is also re-framed into packets by the PCAP export (hub /api/pcap and
// ui/src/pcap.ts), so offsets and protocol length prefixes must stay intact.
// Scrubbers err on the side of masking: a truncated credential at the end of
// the sample is masked to the end, and resynchronisation after a misframe
// only ever skips forward. They must never panic on arbitrary bytes (the
// sample may start mid-connection, or not be the protocol at all).
type rawScrubber func(b []byte)

const rawMask = '*'

func maskBytes(b []byte) {
	for i := range b {
		b[i] = rawMask
	}
}

// rawScrubberFor picks the scrubber for one direction of a dissected
// connection, or nil when no redaction is enabled for that protocol.
func (p *pipeline) rawScrubberFor(proto api.Protocol, isRequest bool) rawScrubber {
	if !p.redactHeaders && !p.redactPGParams {
		return nil
	}
	switch proto {
	case api.ProtocolPostgres:
		if !isRequest {
			return nil // credentials and bind params only travel frontend -> backend
		}
		pw, params := p.redactHeaders, p.redactPGParams
		return func(b []byte) { scrubPostgresRaw(b, pw, params) }
	}
	if !p.redactHeaders {
		return nil
	}
	switch proto {
	case api.ProtocolRedis, api.ProtocolValkey:
		return scrubRESPRaw
	case api.ProtocolAMQP:
		if !isRequest {
			return nil
		}
		return scrubAMQPRaw
	case api.ProtocolMySQL:
		if !isRequest {
			return nil
		}
		return scrubMySQLRaw
	case api.ProtocolMongo:
		if !isRequest {
			return nil
		}
		return scrubMongoRaw
	case api.ProtocolKafka:
		if !isRequest {
			return nil
		}
		return scrubKafkaRaw
	case api.ProtocolDNS:
		return nil
	default:
		// HTTP, WebSocket upgrades, and generic L4 flows whose protocol is
		// unknown: the HTTP scrubber only ever masks after a sensitive header
		// name or `name=` parameter, so it's safe on arbitrary bytes.
		return scrubHTTPRaw
	}
}

// --- HTTP ------------------------------------------------------------------

// scrubHTTPRaw masks sensitiveHeaders values (header lines anywhere in the
// sample, so every message of a keep-alive connection is covered) and
// sensitiveQueryParams values wherever a `name=value` parameter appears: the
// request target, Referer/Location values, and urlencoded form bodies alike.
func scrubHTTPRaw(b []byte) {
	for start := 0; start < len(b); {
		end := bytes.IndexByte(b[start:], '\n')
		lineEnd := len(b)
		if end >= 0 {
			lineEnd = start + end
		}
		line := b[start:lineEnd]
		if colon := bytes.IndexByte(line, ':'); colon > 0 && isHeaderToken(line[:colon]) &&
			sensitiveHeaders[strings.ToLower(string(line[:colon]))] {
			val := line[colon+1:]
			val = bytes.TrimRight(val, "\r")
			i := 0
			for i < len(val) && (val[i] == ' ' || val[i] == '\t') {
				i++
			}
			maskBytes(val[i:])
		}
		start = lineEnd + 1
	}
	scrubParams(b)
}

func isHeaderToken(name []byte) bool {
	for _, c := range name {
		if c <= ' ' || c >= 0x7f || strings.IndexByte("()<>@,;:\\\"/[]?={}", c) >= 0 {
			return false
		}
	}
	return true
}

func isParamNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '_' || c == '-' || c == '.' || c == '%'
}

// scrubParams masks the value of every `name=value` whose name is a
// sensitiveQueryParams entry and that starts a parameter list position: at
// the start of the sample or a line, or after one of `?&; \t`.
func scrubParams(b []byte) {
	for i := 0; i < len(b); i++ {
		if b[i] != '=' {
			continue
		}
		j := i
		for j > 0 && isParamNameByte(b[j-1]) {
			j--
		}
		if j == i || j > 0 && strings.IndexByte("?&; \t\n\r", b[j-1]) < 0 {
			continue
		}
		if !sensitiveQueryParams[strings.ToLower(string(b[j:i]))] {
			continue
		}
		k := i + 1
		for k < len(b) && strings.IndexByte("& \t\r\n#;\"", b[k]) < 0 {
			k++
		}
		maskBytes(b[i+1 : k])
		i = k - 1
	}
}

// --- Redis (RESP) ----------------------------------------------------------

// scrubRESPRaw walks RESP values from the start of the sample. Request arrays
// go through redactSensitiveRedisArgs (AUTH, HELLO ... AUTH, CONFIG SET
// requirepass/masterauth) so raw and parsed redaction agree; arrays in either
// direction also get the value after a requirepass/masterauth element masked,
// which covers a CONFIG GET reply. Inline commands get the same treatment.
func scrubRESPRaw(b []byte) {
	for pos := 0; pos < len(b); {
		next, ok := scrubRESPValue(b, pos, 0)
		if !ok || next <= pos {
			// Misframe (e.g. a sample starting mid-value): resync at the next line.
			nl := bytes.IndexByte(b[pos:], '\n')
			if nl < 0 {
				return
			}
			next = pos + nl + 1
		}
		pos = next
	}
}

// respLine returns the content of the CRLF-terminated line at pos (without
// the CRLF) and the offset just past it; ok=false when the sample ends first.
func respLine(b []byte, pos int) (line []byte, next int, ok bool) {
	i := bytes.Index(b[pos:], []byte("\r\n"))
	if i < 0 {
		return nil, len(b), false
	}
	return b[pos : pos+i], pos + i + 2, true
}

func respInt(line []byte) (int, bool) {
	if len(line) == 0 || len(line) > 10 {
		return 0, false
	}
	neg := line[0] == '-'
	if neg {
		line = line[1:]
	}
	n := 0
	for _, c := range line {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	if neg {
		return -n, true
	}
	return n, true
}

type respSpan struct{ start, end int }

// scrubRESPValue scrubs the value at pos and returns the offset past it.
// ok=false on a misframe or a value cut by the end of the sample.
func scrubRESPValue(b []byte, pos, depth int) (int, bool) {
	if pos >= len(b) || depth > 8 {
		return pos, false
	}
	switch b[pos] {
	case '+', '-', ':', '_', ',', '#', '(':
		_, next, ok := respLine(b, pos+1)
		return next, ok
	case '$', '!', '=':
		line, next, ok := respLine(b, pos+1)
		n, nok := respInt(line)
		if !ok || !nok {
			return next, false
		}
		if n < 0 {
			return next, true
		}
		if next+n+2 > len(b) {
			return len(b), false
		}
		return next + n + 2, true
	case '*', '~', '>', '%', '|':
		line, next, ok := respLine(b, pos+1)
		n, nok := respInt(line)
		if !ok || !nok {
			return next, false
		}
		if b[pos] == '%' || b[pos] == '|' {
			n *= 2
		}
		if n < 0 {
			return next, true
		}
		var args []string
		var spans []respSpan
		bulkOnly := true
		cur := next
		for i := 0; i < n; i++ {
			if cur >= len(b) {
				scrubRESPArgs(b, args, spans, true)
				return len(b), false
			}
			if b[cur] == '$' {
				l, after, lok := respLine(b, cur+1)
				ln, lnok := respInt(l)
				if !lok || !lnok {
					scrubRESPArgs(b, args, spans, true)
					return after, false
				}
				if ln >= 0 {
					end := after + ln
					if end+2 > len(b) {
						// Cut mid-argument: record what's there so a credential
						// position is still masked to the end of the sample.
						args = append(args, string(b[min(after, len(b)):]))
						spans = append(spans, respSpan{min(after, len(b)), len(b)})
						scrubRESPArgs(b, args, spans, true)
						return len(b), false
					}
					args = append(args, string(b[after:end]))
					spans = append(spans, respSpan{after, end})
					cur = end + 2
					continue
				}
				cur = after
				continue
			}
			bulkOnly = false
			nxt, vok := scrubRESPValue(b, cur, depth+1)
			if !vok {
				return nxt, false
			}
			cur = nxt
		}
		if bulkOnly {
			scrubRESPArgs(b, args, spans, false)
		}
		return cur, true
	default:
		// Inline command: a plain text line, split on spaces.
		line, next, ok := respLine(b, pos)
		if !ok {
			line = b[pos:]
		}
		var args []string
		var spans []respSpan
		for i := 0; i < len(line); {
			for i < len(line) && line[i] == ' ' {
				i++
			}
			j := i
			for j < len(line) && line[j] != ' ' {
				j++
			}
			if j > i {
				args = append(args, string(line[i:j]))
				spans = append(spans, respSpan{pos + i, pos + j})
			}
			i = j
		}
		scrubRESPArgs(b, args, spans, !ok)
		return next, ok
	}
}

// scrubRESPArgs masks the credential positions of one command/reply. When
// truncated, the command was cut by the end of the sample, so a sensitive
// command masks every argument it has — including the partial last one.
func scrubRESPArgs(b []byte, args []string, spans []respSpan, truncated bool) {
	if len(args) == 0 {
		return
	}
	cmd := strings.ToUpper(args[0])
	if truncated && (cmd == "AUTH" || cmd == "HELLO" || cmd == "CONFIG") {
		for _, s := range spans[1:] {
			maskBytes(b[s.start:s.end])
		}
		return
	}
	if out, ok := redactSensitiveRedisArgs(args); ok {
		for i := range out {
			if out[i] == redactedValue && args[i] != redactedValue {
				maskBytes(b[spans[i].start:spans[i].end])
			}
		}
	}
	for i := 0; i+1 < len(args); i++ {
		if strings.EqualFold(args[i], "requirepass") || strings.EqualFold(args[i], "masterauth") {
			maskBytes(b[spans[i+1].start:spans[i+1].end])
		}
	}
}

// --- Postgres --------------------------------------------------------------

// scrubPostgresRaw walks frontend messages: leading untyped messages
// (SSLRequest, StartupMessage, CancelRequest) are skipped, a PasswordMessage
// / SASL response ('p') is masked when password is set, and Bind ('B')
// parameter values when params is set — mirroring redactPGParams.
func scrubPostgresRaw(b []byte, password, params bool) {
	pos := 0
	// Untyped messages start with a 4-byte length and a 4-byte code whose top
	// byte is never a printable message type; at most two precede typed ones.
	for k := 0; k < 2 && pos+8 <= len(b); k++ {
		n := int(binary.BigEndian.Uint32(b[pos:]))
		code := binary.BigEndian.Uint32(b[pos+4:])
		if n < 8 || n > 10000 || (code != 196608 && code != 80877103 && code != 80877102 && code != 80877104) {
			break
		}
		pos += n
	}
	for pos+5 <= len(b) {
		typ := b[pos]
		n := int(binary.BigEndian.Uint32(b[pos+1:]))
		if n < 4 {
			return
		}
		body := pos + 5
		end := pos + 1 + n
		cut := end > len(b)
		if cut {
			end = len(b)
		}
		switch {
		case typ == 'p' && password:
			maskBytes(b[body:end])
		case typ == 'B' && params:
			scrubPGBind(b[body:end])
		}
		if cut {
			return
		}
		pos = end
	}
	if pos < len(b) && pos+5 > len(b) && password && b[pos] == 'p' {
		maskBytes(b[pos+1:])
	}
}

// scrubPGBind masks the parameter values of a Bind body: portal\0 stmt\0
// int16 nfmt, nfmt*int16, int16 nparams, then per param int32 len + bytes.
// If the layout can't be followed, everything after the names is masked.
func scrubPGBind(m []byte) {
	i := bytes.IndexByte(m, 0)
	if i < 0 {
		return
	}
	j := bytes.IndexByte(m[i+1:], 0)
	if j < 0 {
		return
	}
	pos := i + 1 + j + 1
	start := pos
	fail := func() { maskBytes(m[start:]) }
	if pos+2 > len(m) {
		fail()
		return
	}
	nfmt := int(binary.BigEndian.Uint16(m[pos:]))
	pos += 2 + 2*nfmt
	if pos+2 > len(m) {
		fail()
		return
	}
	np := int(binary.BigEndian.Uint16(m[pos:]))
	pos += 2
	for k := 0; k < np; k++ {
		if pos+4 > len(m) {
			maskBytes(m[pos:])
			return
		}
		l := int(int32(binary.BigEndian.Uint32(m[pos:])))
		pos += 4
		if l <= 0 {
			continue
		}
		end := pos + l
		if end > len(m) {
			maskBytes(m[pos:])
			return
		}
		maskBytes(m[pos:end])
		pos = end
	}
}

// --- AMQP 0-9-1 ------------------------------------------------------------

// scrubAMQPRaw masks the SASL response of Connection.Start-Ok (10,11) and
// Connection.Secure-Ok (10,21) — with the default PLAIN mechanism that's
// "\0user\0password" in clear.
func scrubAMQPRaw(b []byte) {
	pos := 0
	if len(b) >= 8 && string(b[:4]) == "AMQP" {
		pos = 8
	}
	for pos+7 <= len(b) {
		typ := b[pos]
		size := int(binary.BigEndian.Uint32(b[pos+3:]))
		payload := pos + 7
		end := payload + size
		if typ == amqpFrameMethod && size >= 4 && payload+4 <= len(b) {
			class := binary.BigEndian.Uint16(b[payload:])
			method := binary.BigEndian.Uint16(b[payload+2:])
			limit := min(end, len(b))
			switch {
			case class == 10 && method == 11:
				scrubAMQPStartOk(b[payload+4 : limit])
			case class == 10 && method == 21:
				maskLongstr(b[payload+4 : limit])
			}
		}
		if end+1 > len(b) || size > amqpMaxFrame {
			return
		}
		pos = end + 1 // frame-end octet
	}
}

// scrubAMQPStartOk: client-properties (table: uint32 size + bytes),
// mechanism (shortstr), response (longstr), locale (shortstr).
func scrubAMQPStartOk(m []byte) {
	if len(m) < 4 {
		return
	}
	pos := 4 + int(binary.BigEndian.Uint32(m))
	if pos >= len(m) || pos < 4 {
		return
	}
	pos += 1 + int(m[pos])
	if pos > len(m) {
		return
	}
	maskLongstr(m[pos:])
}

func maskLongstr(m []byte) {
	if len(m) < 4 {
		maskBytes(m)
		return
	}
	n := int(binary.BigEndian.Uint32(m))
	end := 4 + n
	if end > len(m) || end < 4 {
		end = len(m)
	}
	maskBytes(m[4:end])
}

// --- MySQL -----------------------------------------------------------------

// scrubMySQLRaw masks the client's authentication phase: in
// HandshakeResponse41 (sequence id 1) everything after the username — the
// auth response, which is the clear password for mysql_clear_password — and
// every later auth-phase packet (AuthSwitchResponse, caching_sha2 full auth).
// The command phase always starts at sequence id 0, which ends the scan.
func scrubMySQLRaw(b []byte) {
	for pos := 0; pos+4 <= len(b); {
		n := int(b[pos]) | int(b[pos+1])<<8 | int(b[pos+2])<<16
		seq := b[pos+3]
		body := pos + 4
		end := min(body+n, len(b))
		if seq == 0 {
			return
		}
		if seq == 1 && n >= 32 && end-body >= 32 {
			// caps(4) maxpkt(4) charset(1) filler(23) username\0 ...
			if u := bytes.IndexByte(b[body+32:end], 0); u >= 0 {
				maskBytes(b[body+32+u+1 : end])
			} else {
				maskBytes(b[body+32 : end])
			}
		} else {
			maskBytes(b[body:end])
		}
		if body+n > len(b) {
			return
		}
		pos = body + n
	}
}

// --- MongoDB ---------------------------------------------------------------

// mongoAuthCommands are the command names whose OP_MSG / OP_QUERY body
// carries credentials (a SASL PLAIN payload is the clear password).
var mongoAuthCommands = [][]byte{[]byte("saslStart\x00"), []byte("saslContinue\x00"), []byte("authenticate\x00"), []byte("copydbsaslstart\x00")}

// scrubMongoRaw masks the body (everything past the 16-byte header) of any
// message whose body names an authentication command.
func scrubMongoRaw(b []byte) {
	for pos := 0; pos+16 <= len(b); {
		n := int(int32(binary.LittleEndian.Uint32(b[pos:])))
		if n < 16 || n > 48<<20 {
			return
		}
		end := min(pos+n, len(b))
		body := b[pos+16 : end]
		for _, c := range mongoAuthCommands {
			if bytes.Contains(body, c) {
				maskBytes(body)
				break
			}
		}
		if pos+n > len(b) {
			return
		}
		pos += n
	}
}

// --- Kafka -----------------------------------------------------------------

// scrubKafkaRaw masks the request body (past api_key/version/correlation_id
// and client_id) of SaslAuthenticate (api key 36), whose auth_bytes are the
// clear "\0user\0password" for SASL/PLAIN.
func scrubKafkaRaw(b []byte) {
	for pos := 0; pos+4 <= len(b); {
		n := int(int32(binary.BigEndian.Uint32(b[pos:])))
		if n < 8 || n > 100<<20 {
			return
		}
		body := pos + 4
		end := min(body+n, len(b))
		if end-body >= 2 && binary.BigEndian.Uint16(b[body:]) == 36 {
			start := body + 8
			if start+2 <= end {
				cl := int(int16(binary.BigEndian.Uint16(b[start:])))
				start += 2
				if cl > 0 {
					start += cl
				}
			}
			if start < end {
				maskBytes(b[start:end])
			}
		}
		if body+n > len(b) {
			return
		}
		pos = body + n
	}
}
