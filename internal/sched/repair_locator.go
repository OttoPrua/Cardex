package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	eventFailureLocator = "failure_locator"
	// failureLocatorLogLimit is the most of an acceptance log this path will read.
	// A larger or truncated log is not located; the repair prompt keeps its summary.
	failureLocatorLogLimit = 2 << 20
)

// failureLocatorRecord is the append-only event body. The locator array is the
// only document a prompt may project, and only after the attempt row is bound again.
type failureLocatorRecord struct {
	Version       int             `json:"version"`
	AcceptanceLen int             `json:"acceptance_len"`
	Locators      json.RawMessage `json:"locators"`
}

// recordFailureLocators stores verified acceptance coordinates for one failed
// attempt. The switch defaults off: a missing or empty config writes nothing
// and does not read the acceptance log. Integration failures are left for the
// merge path.
func (r *Runner) recordFailureLocators(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt) {
	if r == nil || db == nil || ctx.Err() != nil || !failureLocatorEnabled(r.Home) {
		return
	}
	if attempt.Outcome != model.OutcomeTestsFailed || strings.TrimSpace(attempt.ID) == "" || strings.TrimSpace(card.ID) == "" {
		return
	}
	items := locateAcceptance(ctx, r.Home, card, attempt)
	raw := model.MarshalFailureLocators(items)
	if len(raw) == 0 {
		return
	}
	bound := acceptanceLocatorBound(card, attempt)
	checked, ok := model.ProjectFailureLocators(raw, bound)
	if !ok {
		return
	}
	raw = model.MarshalFailureLocators(model.BindFailureLocators(checked, bound))
	if len(raw) == 0 {
		return
	}
	body, err := json.Marshal(failureLocatorRecord{
		Version: model.FailureLocatorVersion, AcceptanceLen: len(card.Acceptance), Locators: raw,
	})
	if err != nil || len(body) == 0 {
		return
	}
	_ = db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + attempt.ID,
		Type:   eventFailureLocator,
		Data:   body,
	})
}

func failureLocatorEnabled(home string) bool {
	home = strings.TrimSpace(home)
	if home == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return false
	}
	var top struct {
		FailureLocator *bool `json:"failure_locator"`
	}
	if json.Unmarshal(data, &top) != nil || top.FailureLocator == nil {
		return false
	}
	return *top.FailureLocator
}

func acceptanceLocatorBound(card model.Card, attempt model.Attempt) model.FailureLocateBound {
	head := strings.TrimSpace(attempt.HeadCommit)
	return model.FailureLocateBound{
		Phase:         model.FailurePhaseAcceptance,
		SourceCard:    card.ID,
		AttemptID:     attempt.ID,
		CandidateHead: head,
		TestedHead:    head,
		AcceptanceLen: len(card.Acceptance),
	}
}

func locateAcceptance(ctx context.Context, home string, card model.Card, attempt model.Attempt) []model.FailureLocator {
	head := strings.TrimSpace(attempt.HeadCommit)
	repo := strings.TrimSpace(attempt.Worktree)
	if !model.ValidFailureCommit(head) || repo == "" || ctx.Err() != nil {
		return nil
	}
	if got, err := failureLocatorHead(ctx, repo); err != nil || got != head {
		return nil
	}
	blocks, ok := readAcceptanceBlocks(home, attempt, card.Acceptance)
	if !ok {
		return nil
	}
	bound := acceptanceLocatorBound(card, attempt)
	if !bound.Valid() {
		return nil
	}
	var found []model.FailureLocator
	for _, block := range blocks {
		if block.exit <= 0 {
			continue
		}
		known, names := baselineNames(home, attempt, block.command)
		req := harvest.FailureLocateRequest{
			Enabled:           true,
			Bound:             bound,
			RecordedCandidate: head,
			Acceptance:        append([]string(nil), card.Acceptance...),
			CheckIndex:        block.index,
			Output:            block.output,
			Exit:              block.exit,
			Repo:              repo,
			BaselineKnown:     known,
			BaselineNames:     names,
			TreeAvailable:     true,
		}
		found = append(found, harvest.LocateFailures(ctx, req)...)
	}
	return model.BindFailureLocators(found, bound)
}

func baselineNames(home string, attempt model.Attempt, command string) (bool, []string) {
	sum, err := harvest.LoadSummary(harvest.SummaryPath(home, attempt))
	if err != nil {
		return false, nil
	}
	for _, item := range sum.Acceptance {
		if item.Command != command || item.Baseline == nil || item.Baseline.Status != "compared" {
			continue
		}
		return true, append([]string(nil), item.Baseline.Still...)
	}
	return false, nil
}

type acceptanceBlock struct {
	command string
	index   int
	exit    int
	output  string
}

func readAcceptanceBlocks(home string, attempt model.Attempt, acceptance []string) ([]acceptanceBlock, bool) {
	path := filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), "acceptance.log")
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > failureLocatorLogLimit {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, failureLocatorLogLimit+1))
	if err != nil || len(data) == 0 || len(data) > failureLocatorLogLimit {
		return nil, false
	}
	return splitAcceptanceLog(string(data), acceptance)
}

func splitAcceptanceLog(log string, acceptance []string) ([]acceptanceBlock, bool) {
	type want struct {
		command string
		index   int
	}
	var wanted []want
	for i, command := range acceptance {
		command = strings.TrimSpace(command)
		if command == "" {
			continue
		}
		wanted = append(wanted, want{command: command, index: i})
	}
	if len(wanted) == 0 {
		return nil, false
	}
	lines := strings.Split(strings.ReplaceAll(log, "\r\n", "\n"), "\n")
	var blocks []acceptanceBlock
	var cur *acceptanceBlock
	flush := func() {
		if cur == nil {
			return
		}
		blocks = append(blocks, *cur)
		cur = nil
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "omitted ") && strings.HasSuffix(line, " bytes") {
			return nil, false
		}
		if command, exitCode, ok := parseAcceptanceHeader(line); ok {
			flush()
			cur = &acceptanceBlock{command: command, exit: exitCode}
			continue
		}
		if cur == nil {
			if strings.TrimSpace(line) == "" {
				continue
			}
			return nil, false
		}
		if cur.output != "" {
			cur.output += "\n"
		}
		cur.output += line
	}
	flush()
	if len(blocks) != len(wanted) {
		return nil, false
	}
	for i := range blocks {
		if blocks[i].command != wanted[i].command {
			return nil, false
		}
		blocks[i].index = wanted[i].index
	}
	return blocks, true
}

func parseAcceptanceHeader(line string) (string, int, bool) {
	const prefix = "command="
	if !strings.HasPrefix(line, prefix) {
		return "", 0, false
	}
	rest := line[len(prefix):]
	if len(rest) < 2 || rest[0] != '"' {
		return "", 0, false
	}
	end := 1
	for end < len(rest) {
		if rest[end] == '\\' {
			end += 2
			if end > len(rest) {
				return "", 0, false
			}
			continue
		}
		if rest[end] == '"' {
			end++
			break
		}
		end++
	}
	if end > len(rest) || rest[end-1] != '"' {
		return "", 0, false
	}
	command, err := strconv.Unquote(rest[:end])
	if err != nil || strings.TrimSpace(command) == "" {
		return "", 0, false
	}
	var exitCode int
	var duration string
	n, scanErr := fmt.Sscanf(rest[end:], " exit=%d duration=%s", &exitCode, &duration)
	if scanErr != nil || n != 2 || duration == "" {
		return "", 0, false
	}
	return command, exitCode, true
}

func failureLocatorHead(ctx context.Context, repo string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "HEAD")
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// loadRepairLocators returns coordinates whose source attempt still names the
// commit this repair is about to edit. A mismatch, a damaged event, or a
// closed switch returns false.
func loadRepairLocators(ctx context.Context, db *store.Store, home string, card model.Card, attempt model.Attempt) ([]byte, model.FailureLocateBound, bool) {
	if db == nil || ctx.Err() != nil || !failureLocatorEnabled(home) {
		return nil, model.FailureLocateBound{}, false
	}
	if card.Kind != model.KindRepair && card.Kind != model.KindRebase {
		return nil, model.FailureLocateBound{}, false
	}
	current := strings.TrimSpace(attempt.BaseCommit)
	repo := strings.TrimSpace(attempt.Worktree)
	if !model.ValidFailureCommit(current) || repo == "" {
		return nil, model.FailureLocateBound{}, false
	}
	if head, err := failureLocatorHead(ctx, repo); err != nil || head != current {
		return nil, model.FailureLocateBound{}, false
	}
	seen := map[string]bool{}
	cur := card
	for hops := 0; hops < 8 && cur.ID != "" && !seen[cur.ID]; hops++ {
		seen[cur.ID] = true
		if raw, bound, ok := latestRepairLocators(ctx, db, cur, current); ok {
			return raw, bound, true
		}
		if len(cur.Deps) == 0 || strings.TrimSpace(cur.Deps[0]) == "" {
			break
		}
		parent, err := db.GetCard(ctx, strings.TrimSpace(cur.Deps[0]))
		if err != nil {
			return nil, model.FailureLocateBound{}, false
		}
		cur = parent
	}
	return nil, model.FailureLocateBound{}, false
}

func latestRepairLocators(ctx context.Context, db *store.Store, card model.Card, current string) ([]byte, model.FailureLocateBound, bool) {
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil {
		return nil, model.FailureLocateBound{}, false
	}
	order := make([]int, 0, len(attempts))
	for i := range attempts {
		if strings.TrimSpace(attempts[i].HeadCommit) == current {
			order = append(order, i)
		}
	}
	sort.Slice(order, func(a, b int) bool {
		if attempts[order[a]].Index != attempts[order[b]].Index {
			return attempts[order[a]].Index > attempts[order[b]].Index
		}
		return attempts[order[a]].ID > attempts[order[b]].ID
	})
	for _, i := range order {
		src := attempts[i]
		events, err := db.ListEvents(ctx, "attempt:"+src.ID)
		if err != nil {
			return nil, model.FailureLocateBound{}, false
		}
		for j := len(events) - 1; j >= 0; j-- {
			if events[j].Type != eventFailureLocator {
				continue
			}
			raw, bound, ok := projectStoredLocators(events[j].Data, card, src)
			if ok {
				return raw, bound, true
			}
		}
	}
	return nil, model.FailureLocateBound{}, false
}

func projectStoredLocators(data []byte, card model.Card, attempt model.Attempt) ([]byte, model.FailureLocateBound, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var rec failureLocatorRecord
	if err := dec.Decode(&rec); err != nil {
		return nil, model.FailureLocateBound{}, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, model.FailureLocateBound{}, false
	}
	if rec.Version != model.FailureLocatorVersion || rec.AcceptanceLen != len(card.Acceptance) {
		return nil, model.FailureLocateBound{}, false
	}
	bound := acceptanceLocatorBound(card, attempt)
	items, ok := model.ProjectFailureLocators(rec.Locators, bound)
	if !ok {
		return nil, model.FailureLocateBound{}, false
	}
	items = model.BindFailureLocators(items, bound)
	raw := model.MarshalFailureLocators(items)
	if len(raw) == 0 {
		return nil, model.FailureLocateBound{}, false
	}
	return raw, bound, true
}
