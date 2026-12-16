package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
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

func TestQMPFailedWriteKeepsTheEvents(t *testing.T) {
	ours, theirs, err := unixPair()
	if err != nil {
		t.Fatal(err)
	}
	// QEMU reports its shutdown and exits before ogvm's next command, and
	// before the reader sees the event.
	if _, err := fmt.Fprintln(theirs, `{"event": "SHUTDOWN", "data": {"reason": "guest-shutdown"}}`); err != nil {
		t.Fatal(err)
	}
	theirs.Close()
	q := &QMP{conn: ours, reader: bufio.NewScanner(ours), pending: map[uint64]chan Message{},
		Events: make(chan Message, 64), done: make(chan struct{})}
	if _, err := q.Call("system_powerdown", nil); err == nil {
		t.Fatal("a command reached an exited QEMU")
	}
	start := time.Now()
	go q.readLoop()
	// The reader reads to the end, then the event must be there.
	<-q.Done()
	if q.Ended().Before(start) || q.Ended().After(time.Now()) {
		t.Fatalf("ended at %v", q.Ended())
	}
	select {
	case e := <-q.Events:
		if e.Event != "SHUTDOWN" {
			t.Fatalf("event %+v", e)
		}
	default:
		t.Fatalf("the event was lost: %v", q.Err())
	}
	q.Close()
}

// unixPair is a connected pair of Unix stream sockets.
func unixPair() (net.Conn, net.Conn, error) {
	l, err := net.Listen("unix", filepath.Join(os.TempDir(), fmt.Sprintf("qmp-%d.sock", time.Now().UnixNano())))
	if err != nil {
		return nil, nil, err
	}
	defer l.Close()
	ours, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		return nil, nil, err
	}
	theirs, err := l.Accept()
	if err != nil {
		ours.Close()
		return nil, nil, err
	}
	return ours, theirs, nil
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
