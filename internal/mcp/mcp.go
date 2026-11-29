// Package mcp is a small Model Context Protocol server: JSON-RPC 2.0 with
// the tools capability only, over newline-delimited stdio or streamable
// HTTP (plain JSON responses, no server-initiated messages). It has no
// dependencies, which keeps the plane a single small binary.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
)

// ProtocolVersions are the MCP revisions this server speaks, newest first.
var ProtocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// Tool is one tool the server offers.
type Tool struct {
	Name        string
	Title       string
	Description string
	InputSchema json.RawMessage
	Annotations *Annotations
	// Handler runs the tool. A returned error is shown to the model as a
	// failed tool result, not as a protocol error.
	Handler func(ctx context.Context, args json.RawMessage) (*Result, error)
}

// Annotations are hints about a tool's behaviour.
type Annotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

// Result is a tool's text result.
type Result struct {
	Text    string
	IsError bool
}

// Text returns a successful text result.
func Text(s string) *Result { return &Result{Text: s} }

// Textf returns a successful text result built with fmt.Sprintf.
func Textf(format string, args ...any) *Result { return &Result{Text: fmt.Sprintf(format, args...)} }

// Server dispatches MCP requests to tools.
type Server struct {
	Name         string
	Version      string
	Instructions string
	Logger       *slog.Logger

	tools []Tool
	index map[string]int
}

// NewServer returns a server offering tools in the given order.
func NewServer(name, version, instructions string, tools []Tool) *Server {
	s := &Server{Name: name, Version: version, Instructions: instructions, tools: tools, index: map[string]int{}}
	for i, t := range tools {
		s.index[t.Name] = i
	}
	return s
}

func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// JSON-RPC error codes.
const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Handle processes one JSON-RPC message and returns the encoded response,
// or nil for notifications and responses, which need no answer.
func (s *Server) Handle(ctx context.Context, raw []byte) []byte {
	var m message
	if err := json.Unmarshal(raw, &m); err != nil {
		return encode(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{codeParse, "parse error"}})
	}
	if m.Method == "" {
		return nil // a response to a server request; we send none
	}
	if len(m.ID) == 0 || string(m.ID) == "null" {
		return nil // notification: initialized, cancelled, ...
	}
	res, rerr := s.dispatch(ctx, m)
	out := response{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr}
	if rerr == nil && res == nil {
		out.Result = struct{}{}
	}
	return encode(out)
}

func encode(r response) []byte {
	b, err := json.Marshal(r)
	if err != nil {
		b, _ = json.Marshal(response{JSONRPC: "2.0", ID: r.ID, Error: &rpcError{codeInternal, err.Error()}})
	}
	return b
}

func (s *Server) dispatch(ctx context.Context, m message) (any, *rpcError) {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		}
		json.Unmarshal(m.Params, &p) //nolint:errcheck // all fields optional
		v := ProtocolVersions[0]
		if slices.Contains(ProtocolVersions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		s.log().Debug("mcp client initialized", "client", p.ClientInfo.Name, "client_version", p.ClientInfo.Version, "protocol", v)
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
			"instructions":    s.Instructions,
		}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		list := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			d := map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema}
			if t.Title != "" {
				d["title"] = t.Title
			}
			if t.Annotations != nil {
				d["annotations"] = t.Annotations
			}
			list = append(list, d)
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return nil, &rpcError{codeInvalidParams, "bad tools/call params"}
		}
		i, ok := s.index[p.Name]
		if !ok {
			return nil, &rpcError{codeInvalidParams, fmt.Sprintf("unknown tool %q", p.Name)}
		}
		if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
			p.Arguments = json.RawMessage("{}")
		}
		res, err := s.call(ctx, s.tools[i], p.Arguments)
		if err != nil {
			res = &Result{Text: err.Error(), IsError: true}
		}
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": res.Text}},
			"isError": res.IsError,
		}, nil
	case "resources/list":
		return map[string]any{"resources": []any{}}, nil
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	}
	return nil, &rpcError{codeMethodNotFound, fmt.Sprintf("method %q not found", m.Method)}
}

func (s *Server) call(ctx context.Context, t Tool, args json.RawMessage) (res *Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			s.log().Error("tool panicked", "tool", t.Name, "panic", p)
			res, err = nil, fmt.Errorf("internal error in %s", t.Name)
		}
	}()
	res, err = t.Handler(ctx, args)
	if err == nil && res == nil {
		res = &Result{}
	}
	return res, err
}

// maxMessage bounds one incoming message.
const maxMessage = 32 << 20

// HTTPHandler serves the streamable HTTP transport. Each POST carries one
// JSON-RPC message and gets a JSON answer (or 202 for notifications). The
// server opens no event streams, so GET is refused as the spec allows.
func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent) // stateless: nothing to end
			return
		default:
			w.Header().Set("Allow", "POST, DELETE")
			http.Error(w, "this server does not open event streams", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMessage))
		if err != nil {
			http.Error(w, "message too large", http.StatusRequestEntityTooLarge)
			return
		}
		out := s.Handle(r.Context(), body)
		if out == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(out) //nolint:errcheck // client went away
	})
}

// ServeStdio serves newline-delimited JSON-RPC on r and w until r ends or
// ctx is cancelled. Requests run concurrently, so a long tool call does not
// hold up pings or other calls, and notifications/cancelled cancels the
// matching call.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	return Relay(ctx, r, w, func(ctx context.Context, msg []byte) ([]byte, error) {
		return s.Handle(ctx, msg), nil
	})
}

// Relay reads newline-delimited JSON-RPC messages from r, passes each to
// handle concurrently and writes non-empty answers to w, one per line. A
// notifications/cancelled message cancels the context of the request it
// names. If handle fails, the request gets a JSON-RPC error carrying the
// error's text. The fleet plane mcp stdio bridge uses it to forward to a
// running plane.
func Relay(ctx context.Context, r io.Reader, w io.Writer, handle func(context.Context, []byte) ([]byte, error)) error {
	ctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	var (
		wmu      sync.Mutex
		mu       sync.Mutex
		inflight = map[string]context.CancelFunc{}
		wg       sync.WaitGroup
	)
	write := func(b []byte) {
		wmu.Lock()
		defer wmu.Unlock()
		w.Write(append(b, '\n')) //nolint:errcheck // the client went away
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxMessage)
	for sc.Scan() {
		line := slices.Clone(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m message
		if err := json.Unmarshal(line, &m); err == nil && m.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			json.Unmarshal(m.Params, &p) //nolint:errcheck
			mu.Lock()
			if cancel := inflight[string(p.RequestID)]; cancel != nil {
				cancel()
			}
			mu.Unlock()
			continue
		}
		rctx, cancel := context.WithCancel(ctx)
		key := string(m.ID)
		if key != "" {
			mu.Lock()
			inflight[key] = cancel
			mu.Unlock()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			out, err := handle(rctx, line)
			if key != "" {
				mu.Lock()
				delete(inflight, key)
				mu.Unlock()
			}
			if err != nil && len(m.ID) > 0 && m.Method != "" {
				out = encode(response{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{codeInternal, err.Error()}})
			}
			if rctx.Err() != nil && key != "" {
				return // cancelled by the client, which expects no answer
			}
			if len(out) > 0 {
				write(out)
			}
		}()
	}
	// Input ended: let calls in flight finish and answer.
	err := sc.Err()
	wg.Wait()
	return err
}
