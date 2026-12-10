package feishu

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Frame method constants from Feishu/Lark pbbp2 WebSocket protocol.
const (
	FrameMethodControl int32 = 0
	FrameMethodData    int32 = 1
)

// Header is a key-value metadata entry inside a pbbp2.Frame.
type Header struct {
	Key   string
	Value string
}

// Frame mirrors Feishu/Lark's pbbp2.Frame protobuf message without requiring
// protoc or google.golang.org/protobuf.
type Frame struct {
	SeqID           uint64
	LogID           uint64
	Service         int32
	Method          int32
	Headers         []Header
	PayloadEncoding string
	PayloadType     string
	Payload         []byte
	LogIDNew        string
}

// GetHeader returns the first header value matching key, or "".
func (f *Frame) GetHeader(key string) string {
	for _, h := range f.Headers {
		if h.Key == key {
			return h.Value
		}
	}
	return ""
}

// SetHeader updates an existing header or appends a new one.
func (f *Frame) SetHeader(key, value string) {
	for i := range f.Headers {
		if f.Headers[i].Key == key {
			f.Headers[i].Value = value
			return
		}
	}
	f.Headers = append(f.Headers, Header{Key: key, Value: value})
}

// Marshal encodes Frame into standard Protobuf binary wire format.
// Proto2 required fields (SeqID, LogID, Service, Method, Header.Key, Header.Value)
// are always emitted even when zero/empty, which is wire-compatible with both
// proto2 and proto3 decoders.
func (f *Frame) Marshal() []byte {
	var b []byte
	b = appendVarintField(b, 1, f.SeqID)
	b = appendVarintField(b, 2, f.LogID)
	b = appendVarintField(b, 3, uint64(f.Service))
	b = appendVarintField(b, 4, uint64(f.Method))
	for _, h := range f.Headers {
		hb := marshalHeader(h)
		b = appendBytesField(b, 5, hb)
	}
	if f.PayloadEncoding != "" {
		b = appendBytesField(b, 6, []byte(f.PayloadEncoding))
	}
	if f.PayloadType != "" {
		b = appendBytesField(b, 7, []byte(f.PayloadType))
	}
	if len(f.Payload) > 0 {
		b = appendBytesField(b, 8, f.Payload)
	}
	if f.LogIDNew != "" {
		b = appendBytesField(b, 9, []byte(f.LogIDNew))
	}
	return b
}

// UnmarshalFrame decodes a pbbp2.Frame from Protobuf binary wire format,
// safely skipping unknown fields for forward compatibility.
func UnmarshalFrame(raw []byte) (*Frame, error) {
	f := &Frame{}
	i := 0
	for i < len(raw) {
		tag, n := binary.Uvarint(raw[i:])
		if n <= 0 {
			return nil, errors.New("pbbp2: invalid varint tag")
		}
		i += n
		fieldNum := tag >> 3
		if fieldNum == 0 {
			return nil, errors.New("pbbp2: invalid field number 0")
		}
		wireType := tag & 0x7

		switch wireType {
		case 0: // varint
			v, m := binary.Uvarint(raw[i:])
			if m <= 0 {
				return nil, fmt.Errorf("pbbp2: invalid varint for field %d", fieldNum)
			}
			i += m
			switch fieldNum {
			case 1:
				f.SeqID = v
			case 2:
				f.LogID = v
			case 3:
				f.Service = int32(v)
			case 4:
				f.Method = int32(v)
			}
		case 1: // 64-bit fixed
			if i+8 > len(raw) {
				return nil, errors.New("pbbp2: truncated fixed64 field")
			}
			i += 8
		case 2: // length-delimited
			l, m := binary.Uvarint(raw[i:])
			if m <= 0 || l > uint64(len(raw)-i-m) {
				return nil, fmt.Errorf("pbbp2: invalid length for field %d", fieldNum)
			}
			i += m
			val := raw[i : i+int(l)]
			i += int(l)
			switch fieldNum {
			case 5:
				h, err := unmarshalHeader(val)
				if err != nil {
					return nil, err
				}
				f.Headers = append(f.Headers, h)
			case 6:
				f.PayloadEncoding = string(val)
			case 7:
				f.PayloadType = string(val)
			case 8:
				f.Payload = append([]byte(nil), val...)
			case 9:
				f.LogIDNew = string(val)
			}
		case 5: // 32-bit fixed
			if i+4 > len(raw) {
				return nil, errors.New("pbbp2: truncated fixed32 field")
			}
			i += 4
		default:
			return nil, fmt.Errorf("pbbp2: unsupported wire type %d for field %d", wireType, fieldNum)
		}
	}
	return f, nil
}

func marshalHeader(h Header) []byte {
	var b []byte
	b = appendBytesField(b, 1, []byte(h.Key))
	b = appendBytesField(b, 2, []byte(h.Value))
	return b
}

func unmarshalHeader(raw []byte) (Header, error) {
	var h Header
	i := 0
	for i < len(raw) {
		tag, n := binary.Uvarint(raw[i:])
		if n <= 0 {
			return h, errors.New("pbbp2 header: invalid tag")
		}
		i += n
		fieldNum := tag >> 3
		if fieldNum == 0 {
			return h, errors.New("pbbp2 header: invalid field number 0")
		}
		wireType := tag & 0x7
		switch wireType {
		case 0:
			_, m := binary.Uvarint(raw[i:])
			if m <= 0 {
				return h, errors.New("pbbp2 header: invalid varint")
			}
			i += m
		case 1:
			if i+8 > len(raw) {
				return h, errors.New("pbbp2 header: truncated fixed64")
			}
			i += 8
		case 2:
			l, m := binary.Uvarint(raw[i:])
			if m <= 0 || l > uint64(len(raw)-i-m) {
				return h, errors.New("pbbp2 header: invalid length")
			}
			i += m
			val := raw[i : i+int(l)]
			i += int(l)
			switch fieldNum {
			case 1:
				h.Key = string(val)
			case 2:
				h.Value = string(val)
			}
		case 5:
			if i+4 > len(raw) {
				return h, errors.New("pbbp2 header: truncated fixed32")
			}
			i += 4
		default:
			return h, fmt.Errorf("pbbp2 header: unsupported wire type %d", wireType)
		}
	}
	return h, nil
}

func appendVarintField(dst []byte, fieldNum uint64, val uint64) []byte {
	dst = binary.AppendUvarint(dst, (fieldNum<<3)|0)
	return binary.AppendUvarint(dst, val)
}

func appendBytesField(dst []byte, fieldNum uint64, data []byte) []byte {
	dst = binary.AppendUvarint(dst, (fieldNum<<3)|2)
	dst = binary.AppendUvarint(dst, uint64(len(data)))
	return append(dst, data...)
}
