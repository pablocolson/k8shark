package hub

// A minimal protobuf wire-format reader/writer: just enough to speak Hubble's
// Observer.GetFlows (hubble.go) without pulling google.golang.org/protobuf,
// grpc and Cilium's generated API into the hub — the same reasoning as the
// hand-rolled k8s client in k8s.go/capture.go. Only the fields k8shark reads
// are decoded; everything else is skipped by wire type, so newer Cilium
// releases adding fields stay compatible.

import (
	"encoding/binary"
	"errors"
)

var errPBTruncated = errors.New("protobuf: truncated message")

const (
	pbVarint  = 0
	pbFixed64 = 1
	pbBytes   = 2
	pbFixed32 = 5
)

// pbField is one decoded field: its number and wire type, plus the varint
// value or the length-delimited payload (a sub-message, string or bytes).
type pbField struct {
	num  int
	typ  int
	v    uint64
	data []byte
}

// pbEach calls fn for every field of a message, in wire order. Unknown wire
// types (groups) end decoding with an error rather than guessing.
func pbEach(b []byte, fn func(pbField) error) error {
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return errPBTruncated
		}
		if number := key >> 3; number == 0 || number >= 1<<29 {
			return errors.New("protobuf: invalid field number")
		}
		b = b[n:]
		f := pbField{num: int(key >> 3), typ: int(key & 7)}
		switch f.typ {
		case pbVarint:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return errPBTruncated
			}
			f.v, b = v, b[n:]
		case pbFixed64:
			if len(b) < 8 {
				return errPBTruncated
			}
			f.v, b = binary.LittleEndian.Uint64(b), b[8:]
		case pbFixed32:
			if len(b) < 4 {
				return errPBTruncated
			}
			f.v, b = uint64(binary.LittleEndian.Uint32(b)), b[4:]
		case pbBytes:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return errPBTruncated
			}
			f.data, b = b[n:n+int(l)], b[n+int(l):]
		default:
			return errors.New("protobuf: unsupported wire type")
		}
		if err := fn(f); err != nil {
			return err
		}
	}
	return nil
}

// pbAppendTag / pbAppendVarint / pbAppendBytes build request messages.
func pbAppendTag(b []byte, num, typ int) []byte {
	return binary.AppendUvarint(b, uint64(num)<<3|uint64(typ))
}

func pbAppendVarint(b []byte, num int, v uint64) []byte {
	return binary.AppendUvarint(pbAppendTag(b, num, pbVarint), v)
}

func pbAppendBytes(b []byte, num int, data []byte) []byte {
	b = binary.AppendUvarint(pbAppendTag(b, num, pbBytes), uint64(len(data)))
	return append(b, data...)
}
