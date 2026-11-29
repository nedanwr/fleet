package proto

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	req, err := Request(2, "fleet.exec", map[string]any{"cmd": "uname -a"})
	if err != nil {
		t.Fatal(err)
	}
	hello, err := LocalHello(RoleNode, "dev", "stream-v1").Frame()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Response(2, map[string]int{"exit": 0})
	if err != nil {
		t.Fatal(err)
	}
	frames := []*Frame{
		hello,
		req,
		Chunk(2, ChannelStdout, 1, []byte("Linux box 6.8.0\n\x00\xff binary-safe"), false),
		Chunk(2, ChannelStdout, 2, nil, true),
		res,
		Fail(4, Errorf(CodeNotFound, "job %d", 9)),
		{Header: Header{Kind: KindCancel, ID: 6}},
		{Header: Header{Kind: KindPing, ID: 8}},
	}
	for _, f := range frames {
		b, err := Encode(f)
		if err != nil {
			t.Fatalf("encode %s: %v", f.Kind, err)
		}
		got, err := Decode(b)
		if err != nil {
			t.Fatalf("decode %s: %v", f.Kind, err)
		}
		if got.Kind != f.Kind || got.ID != f.ID || got.Method != f.Method ||
			got.Channel != f.Channel || got.Seq != f.Seq || got.EOF != f.EOF ||
			!bytes.Equal(got.Body, f.Body) || !bytes.Equal(got.Payload, f.Payload) {
			t.Errorf("round trip mismatch:\n got  %+v\n want %+v", got, f)
		}
		if (got.Error == nil) != (f.Error == nil) || (got.Error != nil && *got.Error != *f.Error) {
			t.Errorf("error mismatch: got %v want %v", got.Error, f.Error)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]*Frame{
		"unknown kind":         {Header: Header{Kind: "nope", ID: 1}},
		"request without id":   {Header: Header{Kind: KindRequest, Method: "x"}},
		"request without name": {Header: Header{Kind: KindRequest, ID: 1}},
		"stream without chan":  {Header: Header{Kind: KindStream, ID: 1}},
		"payload on response":  {Header: Header{Kind: KindResponse, ID: 1}, Payload: []byte("x")},
		"error without code":   {Header: Header{Kind: KindError, ID: 1, Error: &Error{}}},
		"error on response":    {Header: Header{Kind: KindResponse, ID: 1, Error: &Error{Code: CodeInternal}}},
		"method on response":   {Header: Header{Kind: KindResponse, ID: 1, Method: "x"}},
		"hello without body":   {Header: Header{Kind: KindHello}},
		"oversized payload":    {Header: Header{Kind: KindStream, ID: 1, Channel: ChannelData}, Payload: make([]byte, MaxPayloadSize+1)},
	}
	for name, f := range cases {
		if _, err := Encode(f); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	good, _ := Encode(&Frame{Header: Header{Kind: KindPing, ID: 2}})
	cases := map[string][]byte{
		"empty":            {},
		"wrong format":     append([]byte{99}, good[1:]...),
		"truncated header": good[:len(good)-2],
		"bad json":         {FormatV1, 3, '{', '{', '{'},
		"huge header len":  {FormatV1, 0xff, 0xff, 0xff, 0x0f},
	}
	for name, b := range cases {
		if _, err := Decode(b); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDecodeIgnoresUnknownHeaderFields(t *testing.T) {
	hdr := []byte(`{"k":"ping","id":2,"future":"field"}`)
	b := append([]byte{FormatV1, byte(len(hdr))}, hdr...)
	f, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != KindPing || f.ID != 2 {
		t.Fatalf("got %+v", f)
	}
}

func TestStreamReaderWriter(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	for i := uint64(1); i <= 3; i++ {
		if err := w.WriteFrame(Chunk(2, ChannelStderr, i, []byte("line\n"), i == 3)); err != nil {
			t.Fatal(err)
		}
	}
	r := NewReader(&buf)
	for i := uint64(1); i <= 3; i++ {
		f, err := r.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if f.Seq != i || string(f.Payload) != "line\n" || f.EOF != (i == 3) {
			t.Fatalf("frame %d: %+v", i, f)
		}
	}
	if _, err := r.ReadFrame(); err != io.EOF {
		t.Fatalf("want io.EOF, got %v", err)
	}
}

func TestStreamReaderTruncated(t *testing.T) {
	var buf bytes.Buffer
	_ = NewWriter(&buf).WriteFrame(&Frame{Header: Header{Kind: KindPing, ID: 2}})
	r := NewReader(bytes.NewReader(buf.Bytes()[:buf.Len()-1]))
	if _, err := r.ReadFrame(); err != io.ErrUnexpectedEOF {
		t.Fatalf("want io.ErrUnexpectedEOF, got %v", err)
	}
}

func TestNegotiate(t *testing.T) {
	h := func(role Role, lo, hi uint16) Hello { return Hello{Role: role, MinVersion: lo, MaxVersion: hi} }
	cases := []struct {
		a, b Hello
		want uint16
		code Code
	}{
		{h(RolePlane, 1, 1), h(RoleNode, 1, 1), 1, ""},
		{h(RolePlane, 1, 3), h(RoleNode, 2, 5), 3, ""},
		{h(RolePlane, 2, 4), h(RoleNode, 1, 2), 2, ""},
		{h(RolePlane, 3, 4), h(RoleNode, 1, 2), 0, CodeVersionMismatch},
		{h(RolePlane, 0, 1), h(RoleNode, 1, 1), 0, CodeBadRequest},
		{h(RolePlane, 2, 1), h(RoleNode, 1, 1), 0, CodeBadRequest},
	}
	for _, c := range cases {
		for _, pair := range [][2]Hello{{c.a, c.b}, {c.b, c.a}} {
			got, err := Negotiate(pair[0], pair[1])
			if c.code != "" {
				var pe *Error
				if !errors.As(err, &pe) || pe.Code != c.code {
					t.Errorf("Negotiate(%v, %v): want %s, got %v", pair[0], pair[1], c.code, err)
				}
				continue
			}
			if err != nil || got != c.want {
				t.Errorf("Negotiate(%v, %v) = %d, %v; want %d", pair[0], pair[1], got, err, c.want)
			}
		}
	}
}

func TestIDs(t *testing.T) {
	plane, node := NewIDs(RolePlane), NewIDs(RoleNode)
	seen := map[uint64]bool{}
	for range 100 {
		p, n := plane.Next(), node.Next()
		if p == 0 || n == 0 || seen[p] || seen[n] {
			t.Fatalf("duplicate or zero id: %d %d", p, n)
		}
		seen[p], seen[n] = true, true
		if OpenedBy(p) != RolePlane || OpenedBy(n) != RoleNode {
			t.Fatalf("parity wrong: %d %d", p, n)
		}
	}
}

func FuzzDecode(f *testing.F) {
	good, _ := Encode(Chunk(2, ChannelStdout, 1, []byte("hi"), false))
	f.Add(good)
	f.Add([]byte{FormatV1, 2, '{', '}'})
	f.Fuzz(func(t *testing.T, b []byte) {
		fr, err := Decode(b)
		if err != nil {
			return
		}
		// Anything Decode accepts must re-encode.
		if _, err := Encode(fr); err != nil {
			t.Fatalf("decoded frame does not re-encode: %v", err)
		}
	})
}

func TestStepChannel(t *testing.T) {
	c := StepChannel(ChannelStderr, 12)
	if c != "stderr.12" {
		t.Fatalf("got %q", c)
	}
	base, i, ok := ParseStepChannel(c)
	if !ok || base != ChannelStderr || i != 12 {
		t.Fatalf("parse: %q %d %v", base, i, ok)
	}
	for _, bad := range []Channel{"stdout", ".1", "stdout.x", "stdout.-1"} {
		if _, _, ok := ParseStepChannel(bad); ok {
			t.Errorf("ParseStepChannel(%q) accepted", bad)
		}
	}
}
