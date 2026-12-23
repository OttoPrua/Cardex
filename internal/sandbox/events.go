package sandbox

import (
	"encoding/json"
	"os/exec"
	"runtime"
	"sync"
)

var (
	eventMu sync.Mutex
	events  = map[*exec.Cmd][]Event{}
)

func note(cmd *exec.Cmd, ev Event) {
	eventMu.Lock()
	events[cmd] = append(events[cmd], ev)
	eventMu.Unlock()
}

// Consume returns the events recorded for cmd and clears them.
func Consume(cmd *exec.Cmd) []Event {
	if cmd == nil {
		return nil
	}
	eventMu.Lock()
	defer eventMu.Unlock()
	ev := events[cmd]
	delete(events, cmd)
	return ev
}

// Skip returns cmd unchanged and records one structured sandbox_skipped event.
// Non-macOS Wrap and WrapScoped call this.
func Skip(cmd *exec.Cmd) (*exec.Cmd, error) {
	return skipWith(cmd, map[string]any{
		"message":             "sandbox skipped: not macOS",
		"platform":            runtime.GOOS,
		"requested_isolation": "cardex",
		"effective_isolation": "none",
		"degraded":            true,
		"reason":              "platform_unsupported",
	})
}

// Off returns cmd unchanged for a card created with sandbox off and records one
// structured sandbox_skipped event saying so.
func Off(cmd *exec.Cmd) (*exec.Cmd, error) {
	return skipWith(cmd, map[string]any{
		"message":             "sandbox off: card runs outside the Cardex sandbox",
		"platform":            runtime.GOOS,
		"requested_isolation": "off",
		"effective_isolation": "none",
		"degraded":            false,
		"reason":              "explicit_off",
	})
}

func skipWith(cmd *exec.Cmd, fields map[string]any) (*exec.Cmd, error) {
	if cmd == nil {
		return nil, osErrNil
	}
	payload, _ := json.Marshal(fields)
	note(cmd, Event{Type: "sandbox_skipped", Data: string(payload)})
	return cmd, nil
}
