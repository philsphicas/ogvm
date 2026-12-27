package provision

import (
	"bytes"
	"strings"
)

// Watch observes one boot from the first byte of the serial log. It never
// writes to the guest. Each notification is sent at most once, so even if
// the runner stops listening the console reader will never block.
type Watch struct {
	Prompt  chan struct{}
	Started chan struct{}
	Result  chan Result

	marker   string
	line     []byte
	prompted bool
	started  bool
	factory  bool
}

// Result is the setup script's final message.
type Result struct {
	Factory bool
	Failure string
}

// Observe watches for a login prompt and, if id is set, this VM's setup script.
func Observe(id string, factory bool) *Watch {
	w := &Watch{Prompt: make(chan struct{}, 1), factory: factory}
	if id != "" {
		w.marker = "ogvm-" + id + " "
		w.Started = make(chan struct{}, 1)
		w.Result = make(chan Result, 1)
	}
	return w
}

func (w *Watch) Write(p []byte) (int, error) {
	for _, b := range p {
		if w.prompted && w.marker == "" {
			break
		}
		if b == '\r' || b == '\n' {
			if w.prompted && w.marker != "" && bytes.HasPrefix(w.line, []byte(w.marker)) {
				w.message(string(w.line[len(w.marker):]))
			}
			w.line = w.line[:0]
			continue
		}
		if len(w.line) < 1024 {
			w.line = append(w.line, b)
		}
		// getty does not terminate its prompt with a newline.
		if b == ':' && !w.prompted && bytes.HasSuffix(w.line, []byte("login:")) {
			text := string(w.line)
			// The factory hostname cannot be "Last". After the first
			// boot, a user or a config import could have set it to that.
			// A real last-login banner follows the prompt we stop at.
			if text == "Last login:" && w.factory {
				continue
			}
			if text == "login:" || strings.HasSuffix(text, " login:") {
				w.prompted = true
				w.Prompt <- struct{}{}
			}
		}
	}
	return len(p), nil
}

func (w *Watch) message(text string) {
	switch {
	case text == "started" && !w.started:
		w.started = true
		w.Started <- struct{}{}
		return
	case text == "complete", text == "factory":
		w.Result <- Result{Factory: text == "factory"}
	case strings.HasPrefix(text, "failed "):
		w.Result <- Result{Failure: strings.TrimPrefix(text, "failed ")}
	default:
		return
	}
	w.marker = ""
}
