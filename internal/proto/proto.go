// Package proto defines the wire protocol between the Fleet control plane and
// its nodes.
//
// # Transport
//
// A worker keeps one long-lived WebSocket to the plane. Every WebSocket binary
// message carries exactly one [Frame]. The same encoding also works on any
// ordered byte stream (local IPC between supervisor and worker) by using
// [Writer] and [Reader], which add a length prefix.
//
// # Frame encoding
//
//	+--------+----------------------+--------------+-------------------+
//	| format | header length        | header       | payload           |
//	| 1 byte | uvarint              | JSON         | raw bytes         |
//	+--------+----------------------+--------------+-------------------+
//
// The format byte identifies this byte layout ([FormatV1]) and changes only if
// the layout itself changes. The header is a JSON [Header]. The payload holds
// raw bytes for stream frames (command output, file chunks) so they are never
// base64-encoded.
//
// # Versioning
//
// The message vocabulary is versioned separately from the byte layout. The
// first frame each side sends is a [KindHello] carrying the range of protocol
// versions it speaks; both sides then use the highest version they share (see
// [Negotiate]). Within one protocol version, new optional header fields and
// new methods may be added; receivers ignore unknown header fields and answer
// unknown methods with [CodeUnsupported].
//
// # Calls and streams
//
// A request carries a correlation ID and a method name. The receiver answers
// with exactly one response or error frame echoing that ID. Before the final
// response, the receiver may send any number of stream frames with the same
// ID (stdout, stderr, file data), each with an increasing sequence number per
// channel. Either side may send a cancel frame for an open ID. Both sides may
// initiate requests; see [IDs] for how ID spaces are kept apart.
package proto

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Protocol versions this build speaks. Bump Version when the message
// vocabulary changes incompatibly; raise MinVersion when support for an old
// version is dropped.
const (
	Version    uint16 = 1
	MinVersion uint16 = 1
)

// FormatV1 is the only frame byte layout defined so far.
const FormatV1 byte = 1

// Size limits enforced by the decoder. Output larger than MaxPayloadSize is
// split across several stream frames by the sender.
const (
	MaxHeaderSize  = 64 << 10 // 64 KiB
	MaxPayloadSize = 1 << 20  // 1 MiB
	MaxFrameSize   = 1 + 3 + MaxHeaderSize + MaxPayloadSize
)

// Kind says what a frame is for.
type Kind string

const (
	KindHello    Kind = "hello"  // first frame on a connection; body is Hello
	KindRequest  Kind = "req"    // start a call: ID, Method, Body
	KindResponse Kind = "res"    // successful end of a call: ID, Body
	KindError    Kind = "err"    // failed end of a call: ID, Error
	KindStream   Kind = "stream" // partial output of a call: ID, Channel, Seq, Payload
	KindCancel   Kind = "cancel" // ask the other side to abandon call ID
	KindPing     Kind = "ping"   // liveness probe; ID echoed in the pong
	KindPong     Kind = "pong"
)

// Channel names the logical stream inside a call.
type Channel string

const (
	ChannelStdout Channel = "stdout"
	ChannelStderr Channel = "stderr"
	ChannelStdin  Channel = "stdin"
	ChannelData   Channel = "data" // file contents and other binary transfers
	ChannelLog    Channel = "log"  // progress or diagnostic lines meant for humans
	// ChannelResult carries a final result too large for a response body:
	// the receiver sends the JSON result here and an empty response.
	ChannelResult Channel = "result"
)

// StepChannel names channel ch for step i of a multi-step call, e.g.
// "stdout.2".
func StepChannel(ch Channel, i int) Channel { return Channel(fmt.Sprintf("%s.%d", ch, i)) }

// ParseStepChannel splits a channel made by StepChannel.
func ParseStepChannel(c Channel) (Channel, int, bool) {
	s := string(c)
	dot := strings.LastIndexByte(s, '.')
	if dot <= 0 {
		return c, 0, false
	}
	i, err := strconv.Atoi(s[dot+1:])
	if err != nil || i < 0 {
		return c, 0, false
	}
	return Channel(s[:dot]), i, true
}

// MaxBody is the largest response body a sender puts in the header; larger
// results go on ChannelResult.
const MaxBody = MaxHeaderSize - 1024

// Header is the JSON part of a frame. Field names are kept short because
// stream frames are frequent.
type Header struct {
	Kind    Kind            `json:"k"`
	ID      uint64          `json:"id,omitempty"`
	Method  string          `json:"m,omitempty"`
	Channel Channel         `json:"ch,omitempty"`
	Seq     uint64          `json:"seq,omitempty"`
	EOF     bool            `json:"eof,omitempty"` // last frame on this channel
	Body    json.RawMessage `json:"b,omitempty"`
	Error   *Error          `json:"err,omitempty"`
}

// Frame is one protocol message.
type Frame struct {
	Header
	Payload []byte
}

// Validate checks that the frame has the fields its kind requires and none it
// must not carry. Decode calls it on every frame it returns.
func (f *Frame) Validate() error {
	if len(f.Payload) > MaxPayloadSize {
		return fmt.Errorf("proto: payload %d bytes exceeds limit %d", len(f.Payload), MaxPayloadSize)
	}
	if len(f.Payload) > 0 && f.Kind != KindStream {
		return fmt.Errorf("proto: %s frame must not carry a payload", f.Kind)
	}
	if f.Error != nil && f.Kind != KindError {
		return fmt.Errorf("proto: %s frame must not carry an error", f.Kind)
	}
	if f.Channel != "" && f.Kind != KindStream {
		return fmt.Errorf("proto: %s frame must not carry a channel", f.Kind)
	}
	if f.Method != "" && f.Kind != KindRequest {
		return fmt.Errorf("proto: %s frame must not carry a method", f.Kind)
	}

	switch f.Kind {
	case KindHello:
		if len(f.Body) == 0 {
			return fmt.Errorf("proto: hello frame needs a body")
		}
	case KindRequest:
		if f.ID == 0 || f.Method == "" {
			return fmt.Errorf("proto: request needs an id and a method")
		}
	case KindResponse, KindCancel, KindPing, KindPong:
		if f.ID == 0 {
			return fmt.Errorf("proto: %s frame needs an id", f.Kind)
		}
	case KindError:
		if f.ID == 0 || f.Error == nil || f.Error.Code == "" {
			return fmt.Errorf("proto: error frame needs an id and an error code")
		}
	case KindStream:
		if f.ID == 0 || f.Channel == "" {
			return fmt.Errorf("proto: stream frame needs an id and a channel")
		}
	default:
		return fmt.Errorf("proto: unknown frame kind %q", f.Kind)
	}
	return nil
}

// Request builds a request frame, encoding params as the body.
func Request(id uint64, method string, params any) (*Frame, error) {
	body, err := marshalBody(params)
	if err != nil {
		return nil, err
	}
	return &Frame{Header: Header{Kind: KindRequest, ID: id, Method: method, Body: body}}, nil
}

// Response builds a successful response frame, encoding result as the body.
func Response(id uint64, result any) (*Frame, error) {
	body, err := marshalBody(result)
	if err != nil {
		return nil, err
	}
	return &Frame{Header: Header{Kind: KindResponse, ID: id, Body: body}}, nil
}

// Fail builds an error frame ending call id.
func Fail(id uint64, e *Error) *Frame {
	return &Frame{Header: Header{Kind: KindError, ID: id, Error: e}}
}

// Chunk builds a stream frame carrying data for call id.
func Chunk(id uint64, ch Channel, seq uint64, data []byte, eof bool) *Frame {
	return &Frame{Header: Header{Kind: KindStream, ID: id, Channel: ch, Seq: seq, EOF: eof}, Payload: data}
}

// DecodeBody unmarshals the frame body into v.
func (f *Frame) DecodeBody(v any) error {
	if len(f.Body) == 0 {
		return fmt.Errorf("proto: %s frame has no body", f.Kind)
	}
	return json.Unmarshal(f.Body, v)
}

func marshalBody(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("proto: encode body: %w", err)
	}
	return b, nil
}
