package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Minimal protobuf wire-format helpers. The ESPHome native API only needs
// varints, length-delimited fields and fixed32, so no generated code is used.

type wireType int

const (
	wireVarint  wireType = 0
	wireFixed64 wireType = 1
	wireBytes   wireType = 2
	wireFixed32 wireType = 5
)

// pbWriter appends fields to a message. Like protobuf itself it omits
// fields that hold their default value (zero, false, empty).
type pbWriter struct {
	buf []byte
}

func (w *pbWriter) tag(field int, wt wireType) {
	w.buf = binary.AppendUvarint(w.buf, uint64(field)<<3|uint64(wt))
}

func (w *pbWriter) uvarint(field int, v uint64) {
	if v == 0 {
		return
	}
	w.tag(field, wireVarint)
	w.buf = binary.AppendUvarint(w.buf, v)
}

func (w *pbWriter) boolean(field int, v bool) {
	if v {
		w.uvarint(field, 1)
	}
}

func (w *pbWriter) bytes(field int, b []byte) {
	if len(b) == 0 {
		return
	}
	w.tag(field, wireBytes)
	w.buf = binary.AppendUvarint(w.buf, uint64(len(b)))
	w.buf = append(w.buf, b...)
}

func (w *pbWriter) str(field int, s string) {
	w.bytes(field, []byte(s))
}

func (w *pbWriter) message(field int, m *pbWriter) {
	w.bytes(field, m.buf)
}

func (w *pbWriter) fixed32(field int, v uint32) {
	w.tag(field, wireFixed32)
	w.buf = append(w.buf, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
}

func (w *pbWriter) float32(field int, f float32) {
	if f == 0 {
		return
	}
	w.tag(field, wireFixed32)
	w.buf = binary.LittleEndian.AppendUint32(w.buf, math.Float32bits(f))
}

// pbField is one decoded field. For varint and fixed fields the value is in
// u, for length-delimited fields in b.
type pbField struct {
	num int
	wt  wireType
	u   uint64
	b   []byte
}

var errTruncated = errors.New("protobuf: truncated message")

// parseFields decodes a whole message into its fields in wire order.
func parseFields(data []byte) ([]pbField, error) {
	var out []pbField
	for len(data) > 0 {
		key, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, errTruncated
		}
		data = data[n:]
		f := pbField{num: int(key >> 3), wt: wireType(key & 7)}
		switch f.wt {
		case wireVarint:
			v, n := binary.Uvarint(data)
			if n <= 0 {
				return nil, errTruncated
			}
			f.u, data = v, data[n:]
		case wireFixed32:
			if len(data) < 4 {
				return nil, errTruncated
			}
			f.u, data = uint64(binary.LittleEndian.Uint32(data)), data[4:]
		case wireFixed64:
			if len(data) < 8 {
				return nil, errTruncated
			}
			f.u, data = binary.LittleEndian.Uint64(data), data[8:]
		case wireBytes:
			l, n := binary.Uvarint(data)
			if n <= 0 || uint64(len(data)-n) < l {
				return nil, errTruncated
			}
			f.b, data = data[n:n+int(l)], data[n+int(l):]
		default:
			return nil, fmt.Errorf("protobuf: unsupported wire type %d for field %d", f.wt, f.num)
		}
		out = append(out, f)
	}
	return out, nil
}

// pbMessage gives keyed access to the last occurrence of each field, which
// is the protobuf rule for non-repeated fields.
type pbMessage map[int]pbField

func parseMessage(data []byte) (pbMessage, error) {
	fields, err := parseFields(data)
	if err != nil {
		return nil, err
	}
	m := make(pbMessage, len(fields))
	for _, f := range fields {
		m[f.num] = f
	}
	return m, nil
}

func (m pbMessage) uvarint(field int) uint64 { return m[field].u }
func (m pbMessage) boolean(field int) bool   { return m[field].u != 0 }
func (m pbMessage) str(field int) string     { return string(m[field].b) }
func (m pbMessage) float32(field int) float32 {
	return math.Float32frombits(uint32(m[field].u))
}
