package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	maxPending     = 32
	maxReconnect   = 5
	initialBackoff = 200 * time.Millisecond
	handshakeLimit = 15 * time.Second
)

type envelope struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func parse(data []byte) (envelope, error) {
	var m envelope
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if m.Version != "2.0" {
		return m, errors.New("expected JSON-RPC version 2.0")
	}
	if len(m.ID) > 0 && m.id() == "" {
		return m, errors.New("expected a string or numeric request ID")
	}
	if m.Method == "" && (len(m.ID) == 0 || (len(m.Result) == 0) == (len(m.Error) == 0)) {
		return m, errors.New("invalid JSON-RPC message")
	}
	return m, nil
}

func (m envelope) id() string {
	if len(m.ID) == 0 {
		return ""
	}
	if m.ID[0] == '-' || m.ID[0] >= '0' && m.ID[0] <= '9' {
		return string(m.ID)
	}
	var text string
	if m.ID[0] == '"' && json.Unmarshal(m.ID, &text) == nil {
		encoded, _ := json.Marshal(text)
		return string(encoded)
	}
	return ""
}

func (m envelope) version() string {
	var result struct {
		Version string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(m.Result, &result)
	return result.Version
}

func (m envelope) retryable() bool {
	switch m.Method {
	case "ping", "tools/list":
		return true
	case "tools/call":
		var params struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(m.Params, &params) == nil {
			switch params.Name {
			case "mnemo_search", "mnemo_context", "mnemo_recent", "mnemo_tools", "mnemo_session":
				return true
			}
		}
	}
	return false
}

type call struct {
	msg      envelope
	data     []byte
	attempts int
	sent     bool
}

type session struct {
	child       *child
	initial     call
	initialized []byte
	version     string
	pending     []*call
	initialSent bool
	replaying   bool
	recovered   bool
	handshake   <-chan time.Time
	out         io.Writer
}

// Run keeps one client stdio connection open while replacing its child
// transport. Input belongs to Run and is closed when the session ends.
func Run(ctx context.Context, input io.ReadCloser, output, stderr io.Writer, argv []string) error {
	if len(argv) == 0 {
		return errors.New("missing MCP server command")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer input.Close()
	in := make(chan frame)
	go readFrames(ctx, input, in)
	s := session{out: output}
	defer func() {
		if s.child != nil {
			s.child.stop()
		}
	}()

	var restart <-chan time.Time
	var restarts int
	for {
		if s.child == nil && restart == nil && restarts < maxReconnect {
			if restarts == 0 {
				var err error
				s.child, err = startChild(ctx, argv, stderr)
				if err != nil {
					return fmt.Errorf("start MCP server: %w", err)
				}
			} else {
				restart = time.After(initialBackoff << (restarts - 1))
			}
		}

		var rx <-chan frame
		var broken <-chan error
		var tx chan<- []byte
		var next []byte
		var sent *call
		if s.child != nil {
			rx, broken = s.child.rx, s.child.broken
			switch {
			case len(s.initial.data) > 0 && !s.initialSent:
				tx, next = s.child.tx, s.initial.data
			case s.initialSent && s.handshake == nil && !s.replaying && len(s.initialized) > 0:
				for _, p := range s.pending {
					if !p.sent {
						tx, next, sent = s.child.tx, p.data, p
						break
					}
				}
			}
		}

		var failed error
		select {
		case <-ctx.Done():
			return nil
		case f, ok := <-in:
			if !ok {
				return nil
			}
			if f.err != nil {
				return fmt.Errorf("read MCP client: %w", f.err)
			}
			m, err := parse(f.data)
			if err != nil {
				return fmt.Errorf("read MCP client message: %w", err)
			}
			if restarts >= maxReconnect && s.child == nil && m.Method != "" && len(m.ID) != 0 {
				restarts = 1
			}
			if failed, err = s.clientMessage(m, f.data); err != nil {
				return err
			}
		case f, ok := <-rx:
			switch {
			case !ok:
				failed = io.EOF
			case f.err != nil:
				failed = f.err
			default:
				pending := len(s.pending)
				var err error
				failed, err = s.serverMessage(f.data)
				if err != nil {
					return err
				}
				if len(s.pending) < pending && s.recovered {
					restarts = 0
					s.recovered = false
				}
			}
		case failed = <-broken:
		case <-s.handshake:
			failed = errors.New("MCP server did not finish initialization")
		case tx <- next:
			if sent == nil {
				s.initialSent = true
				s.handshake = time.After(handshakeLimit)
			} else {
				sent.attempts++
				sent.sent = true
			}
		case <-restart:
			restart = nil
			var err error
			s.child, err = startChild(ctx, argv, stderr)
			if err != nil {
				failed = err
			}
		}
		if failed != nil {
			if ctx.Err() != nil {
				return nil
			}
			if s.version == "" && len(s.initial.data) == 0 {
				return fmt.Errorf("MCP server disconnected before initialization: %w", failed)
			}
			if s.child != nil {
				s.child.stop()
				s.child = nil
			}
			fmt.Fprintf(stderr, "MCP server disconnected: %v\n", failed)
			restarts++
			if err := s.disconnected(restarts >= maxReconnect); err != nil {
				return err
			}
		}
	}
}

func (s *session) clientMessage(m envelope, data []byte) (failure, outputErr error) {
	switch m.Method {
	case "initialize":
		if len(m.ID) == 0 {
			return nil, errors.New("MCP initialize must have a request ID")
		}
		if len(s.initial.data) != 0 {
			return nil, s.replyError(m, -32600, "MCP session is already initialized")
		}
		s.initial = call{msg: m, data: data}
		return nil, nil
	case "notifications/initialized":
		if s.version == "" || len(s.initialized) != 0 {
			return nil, nil
		}
		s.initialized = data
		if s.child != nil && !s.replaying {
			return s.enqueue(data), nil
		}
		return nil, nil
	case "notifications/cancelled":
		var params struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &params) == nil {
			id := (envelope{ID: params.RequestID}).id()
			if p := s.take(id, false); p != nil && p.sent && s.child != nil && !s.replaying {
				return s.enqueue(data), nil
			}
			return nil, nil
		}
	}

	if m.Method == "" || len(m.ID) == 0 {
		if s.child != nil && len(s.initialized) > 0 && !s.replaying {
			return s.enqueue(data), nil
		}
		return nil, nil
	}
	if len(s.initialized) == 0 {
		return nil, s.replyError(m, -32600, "MCP session is not initialized")
	}
	if len(s.pending) >= maxPending {
		return nil, s.replyError(m, -32000, "too many pending MCP requests")
	}
	for _, p := range s.pending {
		if p.msg.id() == m.id() {
			return nil, s.replyError(m, -32600, "duplicate pending request ID")
		}
	}
	s.pending = append(s.pending, &call{msg: m, data: data})
	return nil, nil
}

func (s *session) enqueue(data []byte) error {
	select {
	case s.child.tx <- data:
		return nil
	default:
		return errors.New("MCP child transport queue is full")
	}
}

func (s *session) serverMessage(data []byte) (failure, outputErr error) {
	m, err := parse(data)
	if err != nil {
		return fmt.Errorf("decode MCP server message: %w", err), nil
	}
	if s.handshake != nil && m.Method == "" && m.id() == s.initial.msg.id() {
		s.handshake = nil
		version := m.version()
		if s.replaying {
			if version == "" || (s.version != "" && version != s.version) {
				return errors.New("replacement MCP server did not negotiate the original protocol version"), nil
			}
			if s.version == "" {
				s.version = version
				if err := writeFrame(s.out, data); err != nil {
					return err, nil
				}
			}
			if len(s.initialized) != 0 {
				if err := s.enqueue(s.initialized); err != nil {
					return err, nil
				}
			}
			s.replaying = false
			s.recovered = true
			return nil, nil
		}
		if version == "" {
			failure = errors.New("MCP server did not negotiate a protocol version")
			if len(m.Error) != 0 {
				return failure, writeFrame(s.out, data)
			}
			return failure, s.replyError(s.initial.msg, -32000, failure.Error())
		}
		s.version = version
		return nil, writeFrame(s.out, data)
	}
	if s.replaying {
		return nil, nil
	}
	if m.Method == "" && s.take(m.id(), true) == nil {
		return nil, nil // Ignore any reply for a request the client cancelled.
	}
	return nil, writeFrame(s.out, data)
}

func (s *session) take(id string, onlySent bool) *call {
	for i, p := range s.pending {
		if p.msg.id() == id && (!onlySent || p.sent) {
			copy(s.pending[i:], s.pending[i+1:])
			s.pending[len(s.pending)-1] = nil
			s.pending = s.pending[:len(s.pending)-1]
			return p
		}
	}
	return nil
}

func (s *session) disconnected(exhausted bool) error {
	s.initialSent, s.replaying, s.handshake = false, true, nil
	kept := s.pending[:0]
	for _, p := range s.pending {
		if !exhausted && (p.attempts == 0 || p.attempts == 1 && p.msg.retryable()) {
			p.sent = false
			kept = append(kept, p)
		} else if err := s.replyError(p.msg, -32000, "MCP server disconnected before completing request"); err != nil {
			return err
		}
	}
	clear(s.pending[len(kept):])
	s.pending = kept
	return nil
}

func (s *session) replyError(m envelope, code int, message string) error {
	if len(m.ID) == 0 {
		return nil
	}
	response := struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   json.RawMessage `json:"error"`
	}{Version: "2.0", ID: m.ID}
	response.Error, _ = json.Marshal(struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{code, message})
	data, err := json.Marshal(response)
	if err != nil {
		return err
	}
	return writeFrame(s.out, data)
}
