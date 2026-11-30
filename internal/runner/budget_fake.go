package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// StrictBudgetFake is a compiled, local fixture, not a paid-provider transport.
// Each request is separately authorized by the host. The child has no script
// path or network client and cannot generate another request on its own.
const StrictBudgetFake = "cardex-strict-budget-fake-v1"

const budgetFakeMax = 64 * 1024

type BudgetFakeRequest struct {
	Tokens int64  `json:"tokens"`
	File   string `json:"file,omitempty"`
	Text   string `json:"text,omitempty"`
	Meter  string `json:"meter,omitempty"`
	Delay  string `json:"delay,omitempty"`
}

type BudgetFakeReceipt struct {
	Sequence int64 `json:"sequence"`
	Tokens   int64 `json:"tokens"`
}

func ReadBudgetFakeFixture(path string) ([]BudgetFakeRequest, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("strict synthetic fixture must be a regular file")
	}
	f, err := openBudgetFakeFixture(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return nil, errors.New("strict synthetic fixture changed before opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, budgetFakeMax+1))
	if err != nil || len(data) > budgetFakeMax {
		return nil, errors.New("strict synthetic fixture is unreadable or oversized")
	}
	var fixture struct {
		Requests []BudgetFakeRequest `json:"strict_budget_requests"`
	}
	if err := decodeBudgetFake(data, &fixture); err != nil || len(fixture.Requests) == 0 || len(fixture.Requests) > 64 {
		return nil, errors.New("invalid strict synthetic fixture")
	}
	return fixture.Requests, nil
}

func (req BudgetFakeRequest) Bound() (int64, error) {
	if req.Tokens <= 0 || req.Tokens > 1<<48 {
		return 0, errors.New("strict synthetic request bound is unknown")
	}
	if req.File != "" && (len(req.File) > 120 || strings.ContainsAny(req.File, "/\\:\x00") || req.File == "." || req.File == "..") {
		return 0, errors.New("invalid strict synthetic output filename")
	}
	// The protocol cannot modify Git metadata or hidden configuration. The
	// ordinary result artifact is the one admitted exception.
	if strings.HasPrefix(req.File, ".") && req.File != ".cardex-result.md" {
		return 0, errors.New("invalid strict synthetic output filename")
	}
	if req.File == "" && req.Text != "" {
		return 0, errors.New("strict synthetic output content requires a filename")
	}
	switch req.Meter {
	case "", "missing", "malformed", "mismatch":
	default:
		return 0, errors.New("invalid strict synthetic meter mode")
	}
	if req.Delay != "" {
		d, err := time.ParseDuration(req.Delay)
		if err != nil || d < 0 || d > 30*time.Second {
			return 0, errors.New("invalid strict synthetic request delay")
		}
	}
	return req.Tokens, nil
}

func BudgetFakeReadReceipt(s *bufio.Scanner, sequence, bound int64) error {
	if !s.Scan() {
		return errors.New("strict synthetic receipt unavailable")
	}
	// The compiled child emits precisely this frame. Reject duplicate
	// keys, unexpected bytes and partial frames instead of normalizing them.
	expected, _ := json.Marshal(BudgetFakeReceipt{Sequence: sequence, Tokens: bound})
	if !bytes.Equal(s.Bytes(), expected) {
		return errors.New("strict synthetic receipt invalid")
	}
	return nil
}

func BudgetFakeScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	// JSON may expand plain fixture text on the wire.
	s.Buffer(make([]byte, 4096), (6*budgetFakeMax)+4096)
	s.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF && len(data) != 0 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, nil
	})
	return s
}

func decodeBudgetFake(data []byte, into any) error {
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("unexpected strict synthetic stream data")
	}
	return nil
}

func strictBudgetFakeChild() int {
	root, err := os.OpenRoot(".")
	if err != nil {
		return 1
	}
	defer root.Close()
	s := BudgetFakeScanner(os.Stdin)
	for sequence := int64(1); s.Scan(); sequence++ {
		var req BudgetFakeRequest
		if sequence > 64 || decodeBudgetFake(s.Bytes(), &req) != nil {
			return 1
		}
		bound, err := req.Bound()
		if err != nil {
			return 1
		}
		d, _ := time.ParseDuration(req.Delay)
		time.Sleep(d)
		if req.File != "" {
			// Never follow output symlinks or overwrite an existing file.
			f, err := root.OpenFile(req.File, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return 1
			}
			_, werr := io.WriteString(f, req.Text)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				return 1
			}
		}
		switch req.Meter {
		case "missing":
			return 0
		case "malformed":
			fmt.Fprintln(os.Stdout, "{")
			return 0
		case "mismatch":
			bound++
		}
		if err := json.NewEncoder(os.Stdout).Encode(BudgetFakeReceipt{Sequence: sequence, Tokens: bound}); err != nil {
			return 1
		}
	}
	if s.Err() != nil {
		return 1
	}
	return 0
}
