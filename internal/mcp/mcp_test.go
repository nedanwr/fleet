package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testServer() *Server {
	return NewServer("test", "1.0", "be nice", []Tool{
		{
			Name: "echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(_ context.Context, args json.RawMessage) (*Result, error) {
				var a struct{ Say string }
				json.Unmarshal(args, &a)
				return Text(a.Say), nil
			},
		},
		{
			Name: "fail", InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(context.Context, json.RawMessage) (*Result, error) { return nil, errors.New("boom") },
		},
		{
			Name: "slow", InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(ctx context.Context, _ json.RawMessage) (*Result, error) {
				<-ctx.Done()
				return Text("cancelled"), nil
			},
		},
	})
}

type rpcResp struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

func call(t *testing.T, s *Server, msg string) rpcResp {
	t.Helper()
	out := s.Handle(context.Background(), []byte(msg))
	var r rpcResp
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("bad response %q: %v", out, err)
	}
	return r
}

func TestInitializeAndList(t *testing.T) {
	s := testServer()
	r := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"t"}}}`)
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		Instructions    string `json:"instructions"`
		Capabilities    struct {
			Tools map[string]any `json:"tools"`
		} `json:"capabilities"`
	}
	json.Unmarshal(r.Result, &init)
	if init.ProtocolVersion != "2025-06-18" || init.Instructions != "be nice" || init.Capabilities.Tools == nil {
		t.Fatalf("initialize: %s", r.Result)
	}
	r = call(t, s, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	json.Unmarshal(r.Result, &init)
	if init.ProtocolVersion != ProtocolVersions[0] {
		t.Fatalf("unknown version should get the latest, got %q", init.ProtocolVersion)
	}
	if out := s.Handle(context.Background(), []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)); out != nil {
		t.Fatalf("notification answered: %s", out)
	}
	r = call(t, s, `{"jsonrpc":"2.0","id":"x","method":"tools/list"}`)
	var list struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	json.Unmarshal(r.Result, &list)
	if len(list.Tools) != 3 || list.Tools[0].Name != "echo" || string(r.ID) != `"x"` {
		t.Fatalf("tools/list: %s", r.Result)
	}
}

func TestToolsCall(t *testing.T) {
	s := testServer()
	type content struct {
		Content []struct{ Type, Text string } `json:"content"`
		IsError bool                          `json:"isError"`
	}
	r := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"say":"hi"}}}`)
	var c content
	json.Unmarshal(r.Result, &c)
	if c.IsError || len(c.Content) != 1 || c.Content[0].Text != "hi" {
		t.Fatalf("echo: %s", r.Result)
	}
	r = call(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fail"}}`)
	json.Unmarshal(r.Result, &c)
	if !c.IsError || c.Content[0].Text != "boom" {
		t.Fatalf("tool error should be a failed result: %s", r.Result)
	}
	if r = call(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"nope"}}`); r.Error == nil || r.Error.Code != codeInvalidParams {
		t.Fatalf("unknown tool: %+v", r)
	}
	if r = call(t, s, `{"jsonrpc":"2.0","id":4,"method":"what"}`); r.Error == nil || r.Error.Code != codeMethodNotFound {
		t.Fatalf("unknown method: %+v", r)
	}
	if r = call(t, s, `{not json`); r.Error == nil || r.Error.Code != codeParse {
		t.Fatalf("parse error: %+v", r)
	}
}

func TestHTTP(t *testing.T) {
	srv := httptest.NewServer(testServer().HTTPHandler())
	defer srv.Close()
	post := func(body string) *http.Response {
		res, err := http.Post(srv.URL, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" || !bytes.Contains(b, []byte(`"result":{}`)) {
		t.Fatalf("ping: %d %s", res.StatusCode, b)
	}
	res = post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("notification: %d", res.StatusCode)
	}
	res, _ = http.Get(srv.URL)
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", res.StatusCode)
	}
}

func TestHTTPCancel(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(NewServer("t", "1", "", []Tool{{Name: "slow", Handler: func(ctx context.Context, _ json.RawMessage) (*Result, error) {
		close(started)
		<-ctx.Done()
		return Text("cancelled"), nil
	}}}).HTTPHandler())
	defer srv.Close()
	ctx, abort := context.WithTimeout(context.Background(), 5*time.Second)
	defer abort() // runs before srv.Close, so a stuck call cannot hang it
	post := func(sid, body string) (*http.Response, string) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(body))
		req.Header.Set("Mcp-Session-Id", sid)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}
	res, _ := post("", `{"jsonrpc":"2.0","id":0,"method":"initialize"}`)
	sid := res.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("initialize gave no session ID")
	}
	const slow = `{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"slow"}}`
	done := make(chan string, 1)
	go func() { _, b := post(sid, slow); done <- b }()
	select {
	case <-started:
	case b := <-done:
		t.Fatalf("slow call returned early: %s", b)
	case <-ctx.Done():
		t.Fatal("slow call never started")
	}
	if _, b := post(sid, slow); !strings.Contains(b, "already in use") {
		t.Fatalf("duplicate ID: %s", b)
	}
	post(sid, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"\u0061"}}`)
	select {
	case b := <-done:
		if !strings.Contains(b, `"text":"cancelled"`) {
			t.Fatalf("slow call: %s", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("notifications/cancelled did not cancel the call")
	}
}

func TestStdioCancel(t *testing.T) {
	s := testServer()
	inR, inW := io.Pipe()
	var out syncBuf
	done := make(chan error, 1)
	go func() { done <- s.ServeStdio(context.Background(), inR, &out) }()

	io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`+"\n")
	io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n")
	waitFor(t, func() bool { return strings.Contains(out.String(), `"id":2`) })
	if strings.Contains(out.String(), `"id":1`) {
		t.Fatal("slow call answered early")
	}
	io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`+"\n")
	inW.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), `"id":1`) {
		t.Fatalf("cancelled call was answered: %s", out.String())
	}
}

// An idle client that keeps its input open must not hold up shutdown.
func TestStdioContextCancelIdleInput(t *testing.T) {
	inR, _ := io.Pipe()
	defer inR.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- testServer().ServeStdio(ctx, inR, io.Discard) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio blocked on idle input after cancellation")
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// A failed write ends the relay even while the client keeps its input open.
func TestStdioWriteErrorIdleInput(t *testing.T) {
	inR, inW := io.Pipe()
	defer inR.Close()
	done := make(chan error, 1)
	go func() { done <- testServer().ServeStdio(context.Background(), inR, failWriter{}) }()
	io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("err = %v, want the write error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio blocked on idle input after a write error")
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRelayRefusesExcessRequests(t *testing.T) {
	inR, inW := io.Pipe()
	var out syncBuf
	gate := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Relay(context.Background(), inR, &out, func(ctx context.Context, msg []byte) ([]byte, error) {
			<-gate
			return nil, nil
		})
	}()
	for i := range maxInflight {
		fmt.Fprintf(inW, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`+"\n", i)
	}
	io.WriteString(inW, `{"jsonrpc":"2.0","id":"extra","method":"ping"}`+"\n")
	waitFor(t, func() bool { return strings.Contains(out.String(), `"id":"extra","error":{"code":-32603`) })
	close(gate)
	inW.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
