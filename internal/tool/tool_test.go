package tool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRun(t *testing.T) {
	ctx := context.Background()
	if out, err := Run(ctx, strings.NewReader("in"), 0, "cat"); err != nil || string(out) != "in" {
		t.Fatal(out, err)
	}
	if _, err := Run(ctx, nil, 3, "echo", "too long"); err == nil || !strings.Contains(err.Error(), "exceeded 3 bytes") {
		t.Fatalf("output bound: %v", err)
	}
	if _, err := Run(ctx, nil, 0, "sh", "-c", "echo '  why  ' >&2; exit 3"); err == nil || !strings.Contains(err.Error(), "exit status 3: why") {
		t.Fatalf("failure: %v", err)
	}
	if out, err := RunIn(ctx, "/", nil, 0, "pwd"); err != nil || string(out) != "/\n" {
		t.Fatal(out, err)
	}
}

func TestRunCancelKillsTheGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	// The command's own child would create a file after a second, unless
	// cancellation kills the whole group.
	marker := filepath.Join(t.TempDir(), "survived")
	if _, err := Run(ctx, nil, 0, "sh", "-c", "(sleep 1; touch "+marker+") & wait"); err == nil {
		t.Fatal("not cancelled")
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command's child survived the cancellation")
	}
}

func TestRequire(t *testing.T) {
	err := Require("sh", "ogvm-missing-1", "ogvm-missing-2")
	if err == nil || !strings.Contains(err.Error(), "ogvm-missing-1, ogvm-missing-2") {
		t.Fatalf("got %v", err)
	}
}

func TestErrorFromStdout(t *testing.T) {
	_, err := Run(context.Background(), nil, 0, "sh", "-c", "echo the reason; exit 3")
	if err == nil || !strings.Contains(err.Error(), "the reason") {
		t.Fatalf("got %v", err)
	}
}

func TestErrorWithoutDetail(t *testing.T) {
	_, err := Run(context.Background(), nil, 0, "false")
	if err == nil || strings.HasSuffix(err.Error(), ": ") {
		t.Fatalf("got %q", err)
	}
}
