package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// TestChild is a stdio MCP peer in a separate process. It keeps only test
// generation and request receipts on disk, so a child exit loses its session.
func TestChild(t *testing.T) {
	args := os.Args
	if len(args) < 4 || args[len(args)-3] != "--" {
		return
	}
	mode, dir := args[len(args)-2], args[len(args)-1]
	b, _ := os.ReadFile(filepath.Join(dir, "generation"))
	generation, _ := strconv.Atoi(string(b))
	generation++
	if err := os.WriteFile(filepath.Join(dir, "generation"), []byte(strconv.Itoa(generation)), 0600); err != nil {
		os.Exit(2)
	}
	if mode == "startup-retry" && generation == 1 {
		os.Exit(1)
	}
	scan := bufio.NewScanner(os.Stdin)
	initialized := false
	for scan.Scan() {
		m, err := parse(scan.Bytes())
		if err != nil {
			os.Exit(3)
		}
		switch m.Method {
		case "initialize":
			fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"protocolVersion\":\"2025-11-25\"}}\n", m.ID)
		case "notifications/initialized":
			initialized = true
		case "notifications/cancelled":
			if mode != "cancel-and-reconnect" || !initialized {
				os.Exit(7)
			}
			var params struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(m.Params, &params) != nil || string(params.RequestID) != `"cancelled-read"` {
				os.Exit(8)
			}
			fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":"cancelled-read","result":{}}`)
			fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"notifications/cancel-observed"}`)
		case "tools/call":
			if !initialized {
				os.Exit(4)
			}
			if mode == "cancel-and-reconnect" && m.id() == `"cancelled-read"` && generation == 1 {
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"notifications/request-observed"}`)
				continue
			}
			if !m.retryable() {
				f, err := os.OpenFile(filepath.Join(dir, "writes"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
				if err != nil {
					os.Exit(5)
				}
				fmt.Fprintln(f, generation)
				f.Close()
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","method":"notifications/message"}`)
				continue // Simulate a write with an unknown result at disconnect.
			}
			if generation == 1 || mode == "retry-exhausted" && generation == 2 {
				os.Exit(1)
			}
			fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"generation\":%d}}\n", m.ID, generation)
		case "ping":
			if !initialized {
				os.Exit(6)
			}
			fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{}}\n", m.ID)
		}
	}
	os.Exit(0)
}

type testSession struct {
	send func(string)
	recv func() envelope
}

func startTestSession(t *testing.T, mode, dir string) testSession {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	clientIn, send := io.Pipe()
	recv, clientOut := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, clientIn, clientOut, io.Discard, []string{exe, "-test.run=^TestChild$", "--", mode, dir})
		_ = clientOut.Close()
	}()
	t.Cleanup(func() {
		cancel()
		_ = send.Close()
		_ = recv.Close()
		select {
		case err := <-done:
			if err != nil && err != io.ErrClosedPipe {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("proxy did not stop after client closed")
		}
	})
	ch := make(chan frame)
	go readFrames(ctx, recv, ch)
	s := testSession{
		send: func(req string) {
			t.Helper()
			if err := writeFrame(send, []byte(req)); err != nil {
				t.Fatal(err)
			}
		},
		recv: func() envelope {
			t.Helper()
			select {
			case f, ok := <-ch:
				if !ok || f.err != nil {
					t.Fatalf("proxy output closed: %v", f.err)
				}
				m, err := parse(f.data)
				if err != nil {
					t.Fatal(err)
				}
				return m
			case <-ctx.Done():
				t.Fatal("timed out waiting for proxy output")
				return envelope{}
			}
		},
	}
	s.send(`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	if got := s.recv(); got.id() != `"init"` || got.version() != "2025-11-25" {
		t.Fatalf("unexpected initialization response: %+v", got)
	}
	s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return s
}

func TestReplaysReadOnlyRequestsAfterReinitializing(t *testing.T) {
	dir := t.TempDir()
	s := startTestSession(t, "recover", dir)
	s.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if got := s.recv(); got.id() != "2" || len(got.Result) == 0 {
		t.Fatalf("healthy request failed: %+v", got)
	}
	s.send(`{"jsonrpc":"2.0","id":"write","method":"tools/call","params":{"name":"unknown_write"}}`)
	if got := s.recv(); got.Method != "notifications/message" {
		t.Fatalf("child did not report receipt of the write: %+v", got)
	}
	s.send(`{"jsonrpc":"2.0","id":"read","method":"tools/call","params":{"name":"mnemo_search"}}`)
	if got := s.recv(); got.id() != `"write"` || !json.Valid(got.Error) {
		t.Fatalf("interrupted write did not receive an error: %+v", got)
	}
	if got := s.recv(); got.id() != `"read"` || string(got.Result) != `{"generation":2}` {
		t.Fatalf("read did not recover on the replacement child: %+v", got)
	}
	log, err := os.ReadFile(filepath.Join(dir, "writes"))
	if err != nil || string(log) != "1\n" {
		t.Fatalf("write was replayed: %q, %v", log, err)
	}
}

func TestInterruptedReadRetriesOnlyOnce(t *testing.T) {
	s := startTestSession(t, "retry-exhausted", t.TempDir())
	s.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mnemo_recent"}}`)
	if got := s.recv(); got.id() != "3" || !json.Valid(got.Error) {
		t.Fatalf("second disconnect did not fail the original request: %+v", got)
	}
	s.send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	if got := s.recv(); got.id() != "4" || len(got.Result) == 0 {
		t.Fatalf("later requests could not use the reconnected session: %+v", got)
	}
}

func TestCancelledReadDropsLateReplyAndIsNotReplayed(t *testing.T) {
	s := startTestSession(t, "cancel-and-reconnect", t.TempDir())
	s.send(`{"jsonrpc":"2.0","id":"cancelled-read","method":"tools/call","params":{"name":"mnemo_search"}}`)
	if got := s.recv(); got.Method != "notifications/request-observed" {
		t.Fatalf("child did not receive the request: %+v", got)
	}
	s.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"cancelled-read"}}`)
	if got := s.recv(); got.Method != "notifications/cancel-observed" {
		t.Fatalf("expected cancellation receipt after discarding the late reply: %+v", got)
	}
	s.send(`{"jsonrpc":"2.0","id":"retry-read","method":"tools/call","params":{"name":"mnemo_search"}}`)
	if got := s.recv(); got.id() != `"retry-read"` || string(got.Result) != `{"generation":2}` {
		t.Fatalf("expected only the uncancelled read to recover on the replacement child: %+v", got)
	}
}

func TestRetriesWhenChildExitsBeforeInitialization(t *testing.T) {
	s := startTestSession(t, "startup-retry", t.TempDir())
	s.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if got := s.recv(); got.id() != "3" || len(got.Result) == 0 {
		t.Fatalf("request failed after startup reconnect: %+v", got)
	}
}

func TestReadFramesAcceptsFramesLargerThanEightMiB(t *testing.T) {
	const size = 8<<20 + 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan frame)
	go readFrames(ctx, bytes.NewReader(append(bytes.Repeat([]byte{'x'}, size), '\n')), out)

	select {
	case got := <-out:
		if got.err != nil || len(got.data) != size {
			t.Fatalf("large frame = %d bytes, error %v, want %d bytes", len(got.data), got.err, size)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out reading large frame")
	}
}
