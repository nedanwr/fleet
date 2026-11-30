package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
