package worker

import (
	"encoding/binary"
	"encoding/hex"
	"math"

	"github.com/pablocolson/k8shark/pkg/api"
)

// Only known response layouts can establish success. Kafka's ApiVersions
// negotiation is the exception: the broker always uses header v0 and puts the
// error code first, even when replying to an unsupported version.
func kafkaOutcomeLayout(key, version int) (flex, supported bool) {
	var firstFlex, last int
	switch key {
	case apiKeyAPIVersions:
		return false, version >= 0
	case apiKeyProduce:
		firstFlex, last = kafkaProduceFlexible, 13
	case apiKeyOffsetCommit:
		firstFlex, last = 8, 10
	case apiKeyOffsetFetch:
		firstFlex, last = 6, 10
	case apiKeyFindCoordinator:
		firstFlex, last = 3, 6
	case apiKeyJoinGroup:
		firstFlex, last = 6, 9
	case apiKeyHeartbeat:
		firstFlex, last = 4, 4
	case apiKeySyncGroup:
		firstFlex, last = 4, 5
	default:
		return false, false
	}
	return version >= firstFlex, version >= 0 && version <= last
}

func kafkaRequestGroupID(key, version int, body []byte) string {
	switch key {
	case apiKeyOffsetCommit, apiKeyOffsetFetch, apiKeyFindCoordinator, apiKeyJoinGroup, apiKeyHeartbeat, apiKeySyncGroup:
	default:
		return ""
	}
	flex, supported := kafkaOutcomeLayout(key, version)
	if !supported {
		return ""
	}
	r := kafkaCursor{b: body, flex: flex}
	r.tags() // request header v2 tags after the classic nullable client ID
	switch {
	case key == apiKeyFindCoordinator && version >= 4:
		if kind := r.take(1); len(kind) != 1 || kind[0] != 0 || r.array() != 1 {
			return "" // not a single consumer-group coordinator lookup
		}
	case key == apiKeyFindCoordinator && version >= 1:
		group := r.text(false)
		if kind := r.take(1); len(kind) == 1 && kind[0] == 0 {
			return string(group)
		}
		return ""
	case key == apiKeyOffsetFetch && version >= 8:
		if r.array() != 1 {
			return "" // don't attribute a batch to just its first group
		}
	}
	return string(r.text(false))
}

func kafkaResponseOutcome(key, version int, body []byte) api.KafkaDetail {
	o := kafkaOutcome{}
	flex, supported := kafkaOutcomeLayout(key, version)
	if !supported {
		return api.KafkaDetail{DecodeState: api.KafkaUnknown}
	}
	r := kafkaCursor{b: body, flex: flex}
	r.tags() // response header v1 tags after the correlation ID
	switch key {
	case apiKeyProduce:
		r.partitionErrors(&o, key, version)
		if version >= 1 {
			r.take(4) // throttle_time_ms
		}
		r.tags()
	case apiKeyOffsetCommit, apiKeyOffsetFetch:
		if version >= 3 {
			r.take(4) // throttle_time_ms
		}
		if key == apiKeyOffsetFetch && version >= 8 {
			for n := r.array(); n > 0 && !r.bad && o.ErrorCode == 0; n-- {
				r.text(false) // group ID
				r.partitionErrors(&o, key, version)
				if o.ErrorCode == 0 {
					r.errorCode(&o)
				}
				r.tags()
			}
		} else {
			r.partitionErrors(&o, key, version)
			if key == apiKeyOffsetFetch && version >= 2 && o.ErrorCode == 0 {
				r.errorCode(&o)
			}
		}
		r.tags()
	case apiKeyFindCoordinator:
		if version >= 1 {
			r.take(4) // throttle_time_ms
		}
		if version < 4 {
			r.errorCode(&o)
			break
		}
		for n := r.array(); n > 0 && !r.bad && o.ErrorCode == 0; n-- {
			r.text(false) // coordinator key
			r.take(4)     // node ID
			r.text(false) // host
			r.take(4)     // port
			r.errorCode(&o)
			r.text(true) // error message
			r.tags()
		}
		r.tags()
	default: // ApiVersions, JoinGroup, SyncGroup, Heartbeat
		if (key == apiKeyJoinGroup && version >= 2) ||
			((key == apiKeySyncGroup || key == apiKeyHeartbeat) && version >= 1) {
			r.take(4) // throttle_time_ms
		}
		r.errorCode(&o)
	}
	switch {
	case o.ErrorCode != 0 || (o.seen && !r.bad):
		o.DecodeState = api.KafkaDecoded
	case o.seen:
		o.DecodeState = api.KafkaPartial
	default:
		o.DecodeState = api.KafkaUnknown
	}
	return o.KafkaDetail
}

type kafkaOutcome struct {
	api.KafkaDetail
	seen bool
}

// kafkaCursor walks only the captured prefix. Every array/tag iteration
// consumes bytes or stops on the first underrun, irrespective of wire counts.
type kafkaCursor struct {
	b    []byte
	flex bool
	bad  bool
}

func (r *kafkaCursor) take(n int) []byte {
	if r.bad || n < 0 || n > len(r.b) {
		r.bad = true
		return nil
	}
	b := r.b[:n]
	r.b = r.b[n:]
	return b
}

func (r *kafkaCursor) uvarint() int {
	if r.bad {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 || n > 5 || v > min(math.MaxUint32, uint64(math.MaxInt)) {
		r.bad = true
		return 0
	}
	r.take(n)
	return int(v)
}

func (r *kafkaCursor) tags() {
	if r.flex {
		for n := r.uvarint(); n > 0 && !r.bad; n-- {
			r.uvarint() // tag ID
			r.take(r.uvarint())
		}
	}
}

func (r *kafkaCursor) i32() int32 {
	if b := r.take(4); b != nil {
		return int32(binary.BigEndian.Uint32(b))
	}
	return 0
}

func (r *kafkaCursor) array() int {
	n := 0
	if r.flex {
		n = r.uvarint() - 1
	} else {
		n = int(r.i32())
	}
	if n < 0 {
		r.bad = true // outcome arrays are non-nullable
	}
	return n
}

func (r *kafkaCursor) text(nullable bool) []byte {
	n := 0
	if r.flex {
		n = r.uvarint() - 1
	} else if b := r.take(2); b != nil {
		n = int(int16(binary.BigEndian.Uint16(b)))
	}
	if nullable && n == -1 {
		return nil
	}
	return r.take(n)
}

func (r *kafkaCursor) errorCode(o *kafkaOutcome) {
	if b := r.take(2); b != nil {
		o.seen = true
		o.ErrorCode = int(int16(binary.BigEndian.Uint16(b)))
	}
}

func (r *kafkaCursor) partitionErrors(o *kafkaOutcome, key, version int) {
	for topics := r.array(); topics > 0 && !r.bad; topics-- {
		isTopicID := (key == apiKeyProduce && version >= 13) || (key != apiKeyProduce && version >= 10)
		var topic []byte
		if isTopicID {
			topic = r.take(16)
		} else {
			topic = r.text(false)
		}
		for parts := r.array(); parts > 0 && !r.bad; parts-- {
			part := r.i32()
			if key == apiKeyOffsetFetch {
				r.take(8) // committed offset
				if version >= 5 {
					r.take(4) // committed leader epoch
				}
				r.text(true) // metadata
			}
			r.errorCode(o)
			if o.ErrorCode != 0 {
				if isTopicID {
					o.ErrorTopic = hex.EncodeToString(topic)
				} else {
					o.ErrorTopic = string(topic)
				}
				o.ErrorPartition = &part
				return
			}
			if key == apiKeyProduce {
				r.skipProducePartitionTail(version)
			}
			r.tags()
		}
		r.tags()
	}
}

func (r *kafkaCursor) skipProducePartitionTail(version int) {
	r.take(8) // base offset
	if version >= 2 {
		r.take(8) // log append time
	}
	if version >= 5 {
		r.take(8) // log start offset
	}
	if version >= 8 {
		for n := r.array(); n > 0 && !r.bad; n-- {
			r.take(4)    // batch index
			r.text(true) // batch error message
			r.tags()
		}
		r.text(true) // partition error message
	}
}
