package binder

import (
	"errors"

	"github.com/gofiber/utils/v2"
)

var ErrMsgPackNotConfigured = errors.New("binder: msgpack is not configured, please check docs: https://docs.gofiber.io/next/guide/advance-format#msgpack")

// maxMsgPackDepth is how deep the arrays and maps of a body may nest, the limit of encoding/json and encoding/xml.
const maxMsgPackDepth = 10_000

var (
	errMsgPackIncomplete = errors.New("binder: the msgpack body ends before its value does")
	errMsgPackDepth      = errors.New("binder: the msgpack body nests too deep")
	errMsgPackFormat     = errors.New("binder: the msgpack body has a byte that is no msgpack format")
)

// MsgPackBinding is the MsgPack binder for MsgPack request body.
type MsgPackBinding struct {
	MsgPackDecoder utils.MsgPackUnmarshal
}

// Name returns the binding name.
func (*MsgPackBinding) Name() string {
	return "msgpack"
}

// Bind parses the request body as MsgPack and returns the result. A body that is not empty has to start with a complete
// MessagePack value, whose arrays and maps nest at most 10,000 deep; the decoder does not get any other.
func (b *MsgPackBinding) Bind(body []byte, out any) error {
	if len(body) > 0 {
		if err := checkMsgPack(body); err != nil {
			return err
		}
	}
	return decodeBody(b.MsgPackDecoder, body, out)
}

// Reset resets the MsgPackBinding binder.
func (b *MsgPackBinding) Reset() {
	b.MsgPackDecoder = nil
}

// UnimplementedMsgpackMarshal returns an error to signal that a MsgPack marshaler must
// be configured before MsgPack support can be used.
func UnimplementedMsgpackMarshal(_ any) ([]byte, error) {
	return nil, ErrMsgPackNotConfigured
}

// UnimplementedMsgpackUnmarshal returns an error to signal that a MsgPack unmarshaler
// must be configured before MsgPack support can be used.
func UnimplementedMsgpackUnmarshal(_ []byte, _ any) error {
	return ErrMsgPackNotConfigured
}

// msgPackFormat is what follows the first byte of a value whose format that byte names.
type msgPackFormat struct {
	length uint8 // the bytes that hold the length of the value
	data   uint8 // the bytes of data besides those the length counts
	values uint8 // the values for each one the length counts, 1 in an array and 2 in a map; 0 when it counts bytes
}

// msgPackFormats are the formats 0xc0 to 0xdf by their first byte, less 0xc0. In every other format, the first byte is a
// small integer or has the length of a short string, array or map in its low bits.
var msgPackFormats = [0x20]msgPackFormat{
	0x00: {}, 0x02: {}, 0x03: {}, // nil, false, true
	0x04: {length: 1}, 0x05: {length: 2}, 0x06: {length: 4}, // bin
	0x07: {length: 1, data: 1}, 0x08: {length: 2, data: 1}, 0x09: {length: 4, data: 1}, // ext, with its type
	0x0a: {data: 4}, 0x0b: {data: 8}, // float
	0x0c: {data: 1}, 0x0d: {data: 2}, 0x0e: {data: 4}, 0x0f: {data: 8}, // uint
	0x10: {data: 1}, 0x11: {data: 2}, 0x12: {data: 4}, 0x13: {data: 8}, // int
	0x14: {data: 2}, 0x15: {data: 3}, 0x16: {data: 5}, 0x17: {data: 9}, 0x18: {data: 17}, // fixext, with its type
	0x19: {length: 1}, 0x1a: {length: 2}, 0x1b: {length: 4}, // str
	0x1c: {length: 2, values: 1}, 0x1d: {length: 4, values: 1}, // array
	0x1e: {length: 2, values: 2}, 0x1f: {length: 4, values: 2}, // map
}

// checkMsgPack reads the first value of a MessagePack body to its end without storing any of it, and refuses one the
// body does not hold as a whole or that nests too deep. A decoder may trust a length that a body declares, so a few bytes
// make it allocate gigabytes, or recurse for each array in another until the stack is full. The process ends then, and no
// recover prevents that.
func checkMsgPack(body []byte) error {
	lacks := uint64(1)             // the values still to come in the innermost array or map, at first in the body itself
	outer := make([]uint64, 0, 16) // the same for the arrays and maps around it
	for len(body) > 0 {
		first := body[0]
		body = body[1:]
		var data, values uint64 // the bytes of data the value has, and the values in it
		nests := false          // whether it is an array or a map, which may have no values
		switch {
		case first < 0x80 || first >= 0xe0: // fixint
		case first < 0x90: // fixmap
			nests, values = true, 2*uint64(first&0x0f)
		case first < 0xa0: // fixarray
			nests, values = true, uint64(first&0x0f)
		case first < 0xc0: // fixstr
			data = uint64(first & 0x1f)
		case first == 0xc1: // never used
			return errMsgPackFormat
		default:
			format := &msgPackFormats[first-0xc0]
			if len(body) < int(format.length) {
				return errMsgPackIncomplete
			}
			var length uint64
			for _, b := range body[:format.length] {
				length = length<<8 | uint64(b)
			}
			body = body[format.length:]
			data = uint64(format.data)
			if nests = format.values > 0; nests {
				values = length * uint64(format.values)
			} else {
				data += length
			}
		}
		if data > uint64(len(body)) {
			return errMsgPackIncomplete
		}
		body = body[data:]

		lacks--
		if nests {
			if len(outer) == maxMsgPackDepth {
				return errMsgPackDepth
			}
			outer = append(outer, lacks)
			lacks = values
		}
		// The value may be the last one of the array or map it is in, and that one the last of the next. An array or
		// a map without values ends right here.
		for lacks == 0 {
			if len(outer) == 0 {
				return nil
			}
			last := len(outer) - 1
			lacks, outer = outer[last], outer[:last]
		}
	}
	return errMsgPackIncomplete
}
