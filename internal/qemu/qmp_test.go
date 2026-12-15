package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// fakeQEMU serves one QMP connection at path: the greeting, then a reply
// from answer to each command, closing the connection right after replying
// to the command last.
func fakeQEMU(t *testing.T, path, last string, answer func(command string) string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := fmt.Fprintln(conn, `{"QMP": {"version": {}}}`); err != nil {
			return
		}
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			var request struct {
				Execute string `json:"execute"`
				ID      uint64 `json:"id"`
			}
			if json.Unmarshal(scanner.Bytes(), &request) != nil {
				return
			}
			if _, err := fmt.Fprintf(conn, `{"return": %s, "id": %d}`+"\n", answer(request.Execute), request.ID); err != nil {
				return
			}
			if request.Execute == last {
				return
			}
		}
	}()
}

func TestQMPReplyBeforeClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	fakeQEMU(t, path, "quit", func(command string) string {
		switch command {
		case "query-name":
			return `{"name": "vm"}`
		case "quit":
			return `{"done": true}`
		}
		return `{}`
	})
	q, err := OpenQMP(context.Background(), path, "vm")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	// QEMU replies, then closes the connection at once: the reply wins.
	result, err := q.Call("quit", nil)
	if err != nil || string(result) != `{"done": true}` {
		t.Fatalf("got %s, %v", result, err)
	}
}

func TestQMPChecksTheName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	fakeQEMU(t, path, "", func(command string) string {
		if command == "query-name" {
			return `{"name": "other"}`
		}
		return `{}`
	})
	if q, err := OpenQMP(context.Background(), path, "vm"); err == nil {
		q.Close()
		t.Fatal("connected to another VM's QMP")
	}
}

func TestQMPHandshakeCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qmp.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	// QEMU accepts but never greets.
	go func() {
		if conn, err := l.Accept(); err == nil {
			defer conn.Close()
			_, _ = conn.Read(make([]byte, 1))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	q, err := OpenQMP(ctx, path, "vm")
	if err == nil {
		q.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("got %v after %v", err, time.Since(start))
	}
}
