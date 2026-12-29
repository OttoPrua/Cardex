package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/apiusage"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/importer"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/positioning"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/scorecard"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

const usageGroupUsage = `usage — read operator reports
purpose: report cost per completed original task without changing the store

parameters:
  report [--objective <id>] [--since <RFC3339>] [--until <RFC3339>] [--json]
`

func cmdUsage(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, usageGroupUsage) {
		return 0
	}
	if args[0] != "report" {
		fmt.Fprintf(stderr, "unknown usage verb %q\n", args[0])
		return 2
	}
	return cmdUsageReport(home, asJSON, args[1:], stdout, stderr)
}

const nodeGroupUsage = `node — read and change design nodes
purpose: list, show, freeze, reopen, or report similar open questions on a design node

parameters:
  list    [--objective <id>] [--pending] --json
  show    <id> --json
  freeze  <id>
  reopen  <id>
  similar-questions [--objective <id>] [--node <id>] --json
`

func cmdNode(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, nodeGroupUsage) {
		return 0
	}
	switch args[0] {
	case "list":
		return nodeList(home, asJSON, args[1:], stdout, stderr)
	case "show":
		return nodeShow(home, asJSON, args[1:], stdout, stderr)
	case "freeze":
		return nodeStatus(home, asJSON, model.NodeFrozen, args[1:], stdout, stderr)
	case "reopen":
		return nodeStatus(home, asJSON, model.NodeReopened, args[1:], stdout, stderr)
	case "similar-questions":
		return nodeSimilarQuestions(home, asJSON, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown node verb %q\n", args[0])
		return 2
	}
}

func nodeList(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("node list", "list design nodes, optionally for one objective", "--json", stdout, stderr)
	objective := fs.String("objective", "", "objective id")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	items, err := db.ListNodes(context.Background(), *objective)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, n := range items {
		fmt.Fprintf(stdout, "%s\t%s\n", n.ID, paintStatus(stdout, false, string(n.Status)))
	}
	return 0
}

func nodeShow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("node show", "show one stored design node", "<id> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "node show <id>")
		return 2
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	n, err := db.GetNode(context.Background(), fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, n, n.ID+"\t"+paintStatus(stdout, asJSON, string(n.Status)))
}

func nodeStatus(home string, asJSON bool, status model.NodeStatus, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("node "+statusVerb(status), "set a design node status to "+string(status), "<id> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "node %s <id>\n", statusVerb(status))
		return 2
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	n, err := db.GetNode(context.Background(), fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch status {
	case model.NodeReopened:
		err = applyNodeReopen(db, &n)
	case model.NodeFrozen:
		err = applyNodeFreeze(db, &n)
	default:
		n.Status = status
		err = db.UpdateNode(context.Background(), &n)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, n, n.ID+"\t"+paintStatus(stdout, asJSON, string(n.Status)))
}

func statusVerb(status model.NodeStatus) string {
	if status == model.NodeFrozen {
		return "freeze"
	}
	return "reopen"
}

const loopReopenUsed = "loop.reopen_used"

type loopReopenNote struct {
	Question string   `json:"question"`
	Freeze   []string `json:"freeze"`
	Replan   string   `json:"replan"`
}

func applyNodeReopen(db *store.Store, n *model.DesignNode) error {
	ctx := context.Background()
	cards, err := db.ListCards(ctx, n.Objective)
	if err != nil {
		return err
	}
	replanID, inFlight := loop.ReplanInFlight(cards, n.ID)
	n.Status = model.NodeReopened
	if err := db.UpdateNode(ctx, n); err != nil {
		return err
	}
	keepReplan := ""
	if inFlight {
		keepReplan = replanID
	}
	d := loop.Deps{Store: db}
	if err := d.PauseUnstartedForReopen(ctx, n.ID, keepReplan, cards); err != nil {
		return err
	}
	if !inFlight {
		card := model.Card{
			Objective: n.Objective,
			Node:      n.ID,
			Kind:      model.KindReplan,
			Title:     "重规划",
			Body:      "重规划\n",
			Tier:      model.DefaultTier(model.KindReplan),
			Status:    model.CardReady,
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			return err
		}
		replanID = card.ID
	}
	questions, err := db.ListQuestions(ctx, n.Objective)
	if err != nil {
		return err
	}
	used, err := usedReopenQuestions(ctx, db, n.ID)
	if err != nil {
		return err
	}
	var freezeIDs []string
	var reopenIDs []string
	qs := question.New(db, nil)
	for _, q := range questions {
		if q.Kind == model.QuestionFreeze && q.Scope == n.ID {
			freezeIDs = append(freezeIDs, q.ID)
			if err := acceptOpenFreeze(ctx, qs, q); err != nil {
				return err
			}
		}
		if q.Kind != model.QuestionReopen || q.Scope != n.ID || used[q.ID] {
			continue
		}
		if !questionConsented(q) && len(q.Options) > 0 && strings.TrimSpace(q.Answer) == "" {
			answered, err := qs.Answer(ctx, q.ID, q.Options[0])
			if err != nil {
				return err
			}
			q = answered
		}
		if questionConsented(q) {
			reopenIDs = append(reopenIDs, q.ID)
		}
	}
	if len(reopenIDs) == 0 {
		if err := appendReopenNote(ctx, db, n.ID, "", freezeIDs, replanID); err != nil {
			return err
		}
	} else {
		for _, id := range reopenIDs {
			if err := appendReopenNote(ctx, db, n.ID, id, freezeIDs, replanID); err != nil {
				return err
			}
		}
	}
	_, err = d.ProtectRecoveredNormalizes(ctx, n.Objective, n.ID, "")
	return err
}

func applyNodeFreeze(db *store.Store, n *model.DesignNode) error {
	ctx := context.Background()
	n.Status = model.NodeFrozen
	if err := db.UpdateNode(ctx, n); err != nil {
		return err
	}
	questions, err := db.ListQuestions(ctx, n.Objective)
	if err != nil {
		return err
	}
	qs := question.New(db, nil)
	for _, q := range questions {
		if q.Kind != model.QuestionFreeze || q.Scope != n.ID {
			continue
		}
		if err := acceptOpenFreeze(ctx, qs, q); err != nil {
			return err
		}
	}
	return nil
}

// acceptOpenFreeze stores an explicit accepting decision on an unanswered
// freeze question. Pending, Blocked, and the reminder loop read Answer.
// A refusal already stored, including 拒绝, is left as it is. 同意 is the
// accepting choice when it is one of the options; otherwise the first listed
// choice is stored. With no options the service accepts any non-empty answer,
// so the same accepting word is stored.
func acceptOpenFreeze(ctx context.Context, qs question.Service, q model.Question) error {
	if strings.TrimSpace(q.Answer) != "" {
		return nil
	}
	_, err := qs.Answer(ctx, q.ID, acceptingFreezeChoice(q.Options))
	return err
}

func acceptingFreezeChoice(options []string) string {
	for _, opt := range options {
		if opt == "同意" {
			return opt
		}
	}
	for _, opt := range options {
		if strings.TrimSpace(opt) != "" {
			return opt
		}
	}
	return "同意"
}

func appendReopenNote(ctx context.Context, db *store.Store, nodeID, questionID string, freezeIDs []string, replanID string) error {
	raw, err := json.Marshal(loopReopenNote{Question: questionID, Freeze: freezeIDs, Replan: replanID})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{Entity: "node:" + nodeID, Type: loopReopenUsed, Data: raw})
}

func usedReopenQuestions(ctx context.Context, db *store.Store, nodeID string) (map[string]bool, error) {
	ev, err := db.ListEvents(ctx, "node:"+nodeID)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, e := range ev {
		if e.Type != loopReopenUsed || len(e.Data) == 0 {
			continue
		}
		var note loopReopenNote
		if err := json.Unmarshal(e.Data, &note); err != nil {
			return nil, err
		}
		if note.Question != "" {
			used[note.Question] = true
		}
	}
	return used, nil
}

func questionConsented(q model.Question) bool {
	if strings.TrimSpace(q.Answer) == "" || len(q.Options) == 0 {
		return false
	}
	return q.Answer == q.Options[0]
}

const questionGroupUsage = `question — list, show, and answer stored questions
purpose: answer goes through question.Service and stores only a listed option

parameters:
  list    --objective --pending --status --limit --since --json
  show    <id> --json
  answer  <id> <option> [--retry] [--channel <id>] [--model <id>] [--note <text>] [--evidence <path> ...] --json
  answer  --file <answers.json> --json
`

func cmdQuestion(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, questionGroupUsage) {
		return 0
	}
	switch args[0] {
	case "list":
		return questionList(home, asJSON, args[1:], stdout, stderr)
	case "show":
		return questionShow(home, asJSON, args[1:], stdout, stderr)
	case "answer":
		return questionAnswer(home, asJSON, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown question verb %q\n", args[0])
		return 2
	}
}

func questionList(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("question list", "list stored questions", "--objective --pending --status --limit --since --json", stdout, stderr)
	objective := fs.String("objective", "", "objective id")
	pending := fs.Bool("pending", false, "show only questions awaiting an answer")
	status := fs.String("status", "", "only questions whose objective has this status")
	limit := fs.Int("limit", 0, "maximum questions to return; 0 means no limit")
	since := fs.String("since", "", "RFC3339 time; list questions with a recorded change after it")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	var statusFilter model.ObjectiveStatus
	if flagSeen(fs, "status") {
		parsed, ok := normalizeObjectiveStatus(*status)
		if !ok || strings.TrimSpace(*status) == "" {
			fmt.Fprintf(stderr, "unrecognized status %s\n", *status)
			return 2
		}
		statusFilter = parsed
	}
	if flagSeen(fs, "limit") && *limit < 0 {
		fmt.Fprintln(stderr, "--limit must be 0 or greater")
		return 2
	}
	var sinceTime *time.Time
	if flagSeen(fs, "since") {
		parsed, err := parseQuestionSince(*since)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		sinceTime = &parsed
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	items, err := db.ListQuestions(ctx, *objective)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for i := range items {
		items[i] = loop.PresentManualQuestion(ctx, db, items[i])
	}
	if *pending {
		unanswered := items[:0]
		for _, item := range items {
			if item.Answer == "" {
				unanswered = append(unanswered, item)
			}
		}
		items = unanswered
	}
	if statusFilter != "" {
		objectives, err := db.ListObjectives(ctx, "")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		byID := make(map[string]model.ObjectiveStatus, len(objectives))
		for _, o := range objectives {
			byID[o.ID] = o.Status
		}
		filtered := items[:0]
		for _, item := range items {
			if byID[item.Objective] == statusFilter {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	if sinceTime != nil {
		changed, err := questionChangedTimes(ctx, db, items)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		filtered := items[:0]
		for _, item := range items {
			at := changed[item.ID]
			// Questions with no recorded clock stay visible so a poll cannot
			// drop an unanswered item that has never been timestamped.
			if at.IsZero() || at.After(*sinceTime) {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	if *limit > 0 && len(items) > *limit {
		items = items[:*limit]
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, q := range items {
		text := q.Text
		if q.Kind == model.QuestionManualIntegration && q.Answer != "" {
			text = q.Answer
		}
		fmt.Fprintf(stdout, "%s\t%s\n", q.ID, text)
	}
	return 0
}

func parseQuestionSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("--since requires an RFC3339 time")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("--since must be RFC3339, got %q", raw)
}

func questionChangedTimes(ctx context.Context, db *store.Store, items []model.Question) (map[string]time.Time, error) {
	out := make(map[string]time.Time, len(items))
	wanted := make(map[string]bool, len(items))
	for _, item := range items {
		wanted[item.ID] = true
		for _, delivery := range item.Deliveries {
			if delivery.At.After(out[item.ID]) {
				out[item.ID] = delivery.At
			}
		}
	}
	latest, err := db.LatestQuestionEventTimes(ctx)
	if err != nil {
		return nil, err
	}
	for id := range wanted {
		if at := latest[id]; at.After(out[id]) {
			out[id] = at
		}
	}
	return out, nil
}

func questionShow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("question show", "show one stored question", "<id> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "question show <id>")
		return 2
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	q, err := db.GetQuestion(context.Background(), fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	q = loop.PresentManualQuestion(context.Background(), db, q)
	return emit(stdout, asJSON, q, q.ID+"\t"+q.Answer)
}

func questionAnswer(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	const usage = "<id> <option> [--retry] [--channel <id>] [--model <id>] [--note <text>] [--evidence <path> ...]"
	fs := newFlagSet("question answer", "save a stored option or a JSON batch of answers", usage+" --json\n  --file <answers.json> --json", stdout, stderr)
	retry := fs.Bool("retry", false, "atomically save approve and return this card to the ready queue")
	file := fs.String("file", "", "read [{\"id\":\"question-id\",\"option\":\"answer\"}]; save in order, stop at the first error")
	channel := fs.String("channel", "", "pin the new reviewer for rereview, or the target card for redev or approve")
	modelName := fs.String("model", "", "pin the model for the selected stage")
	note := fs.String("note", "", "supplemental verification note for rereview")
	var evidence stringsFlag
	fs.Var(&evidence, "evidence", "read-only evidence path for rereview (repeatable)")
	for _, arg := range args {
		if arg == "--" {
			break
		}
		switch flagToken(arg) {
		case "retry", "channel", "model", "note", "evidence":
			args = hoistFlags(fs, args)
		default:
			continue
		}
		break
	}
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	routePin := question.ManualRoute{
		Channel: *channel, Model: *modelName,
		SetChannel: flagSeen(fs, "channel"), SetModel: flagSeen(fs, "model"),
	}
	supplement := flagSeen(fs, "note") || flagSeen(fs, "evidence")
	if supplement && (flagSeen(fs, "file") || fs.Arg(1) != "rereview" || *retry) {
		fmt.Fprintln(stderr, "--note and --evidence are only valid for question answer <id> rereview")
		return 2
	}
	if flagSeen(fs, "note") && strings.TrimSpace(*note) == "" {
		fmt.Fprintln(stderr, "--note requires non-empty text")
		return 2
	}
	if flagSeen(fs, "file") {
		if *file == "" || flagSeen(fs, "retry") || routePin.SetChannel || routePin.SetModel || fs.NArg() != 0 {
			fmt.Fprintln(stderr, "question answer --file <answers.json> cannot be combined with an id, option, --retry, --channel, or --model")
			return 2
		}
		return questionAnswerFile(home, asJSON, *file, stdout, stderr)
	}
	if fs.NArg() < 1 || ((*retry || routePin.Set() || supplement) && fs.NArg() != 2) {
		fmt.Fprintln(stderr, "question answer "+usage)
		return 2
	}
	option := ""
	if fs.NArg() >= 2 {
		option = fs.Arg(1)
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	if *retry {
		result, err := question.AnswerAndRetryRoute(ctx, db, fs.Arg(0), option, routePin)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return emit(stdout, asJSON, result, result.Question+"\t"+result.Answer+"\t"+result.Card+"\t"+string(result.Status))
	}
	svc := loop.GuardOptionalCompletionAnswers(db, question.New(db, nil))
	var q model.Question
	if option == "rereview" || option == "redev" {
		q, _, err = question.AnswerReviewBlocked(ctx, svc, fs.Arg(0), option, routePin, *note, evidence)
	} else if routePin.Set() {
		q, err = question.AnswerWithManualRoute(ctx, db, svc, fs.Arg(0), option, routePin)
	} else {
		q, err = svc.Answer(ctx, fs.Arg(0), option)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, q, q.ID+"\t"+q.Answer)
}

const channelGroupUsage = `channel — read and update channel records
purpose: list, show, set, or check channels. set changes redline, windows, and concurrency

parameters:
  list   --json
  show   <id> --json
  set    --id --runner --redline --concurrency --window name:rule[:tokens] --clear-windows --model
  set    --id <id> --dry-run --model <name> [--model <name> ...]
  set    --id <id> --dry-run [--add-model <name>] [--remove-model <name>]
  set    --id <id> --if-models <token> [--add-model <name>] [--remove-model <name>]
  check  [--probe --channel ID --model ID --confirm-possible-charge]
  import-usage --id <channel> --provider <provider> --input <CodexBar JSON file or ->
  confirm-usage ` + confirmUsageParams + `
  clear-redline-hold --id <channel> [--json]
  clear-exhaustion-pool --id <channel> [--json]
  quote-fixture --help   read offline fixtures; show synthetic amounts only by explicit flag
`

func cmdChannel(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, channelGroupUsage) {
		return 0
	}
	switch args[0] {
	case "list":
		return channelList(home, asJSON, args[1:], stdout, stderr)
	case "show":
		return channelShow(home, asJSON, args[1:], stdout, stderr)
	case "set":
		return channelSet(home, asJSON, args[1:], stdout, stderr)
	case "check":
		return channelCheck(home, asJSON, args[1:], stdout, stderr)
	case "import-usage":
		return channelImportUsage(home, asJSON, args[1:], stdout, stderr)
	case "confirm-usage":
		return channelConfirmUsage(home, asJSON, args[1:], stdout, stderr)
	case "clear-redline-hold":
		return channelClearRedlineHold(home, asJSON, args[1:], stdout, stderr)
	case "clear-exhaustion-pool":
		return channelClearExhaustionPool(home, asJSON, args[1:], stdout, stderr)
	case "quote-fixture":
		return channelQuoteFixture(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown channel verb %q\n", args[0])
		return 2
	}
}

func channelList(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel list", "list stored channels", "--json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	items, err := db.ListChannels(context.Background())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, ch := range items {
		fmt.Fprintf(stdout, "%s\t%s\n", ch.ID, ch.Runner)
	}
	return 0
}

func channelShow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel show", "show one stored channel", "<id> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "channel show <id>")
		return 2
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ch, err := db.GetChannel(context.Background(), fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, ch, ch.ID+"\t"+string(ch.Runner))
}

func channelSet(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel set", "set channel options or preview/edit the model list", "--json", stdout, stderr)
	id := fs.String("id", "", "channel id")
	runnerName := fs.String("runner", "", "runner name")
	engineProfile := fs.String("engine-profile", "", "engines profile name")
	family := fs.String("family", "", "model family")
	redline := &softNumber{name: "redline", kind: numberFloat}
	concurrency := &softNumber{name: "concurrency", kind: numberInt}
	fs.Var(redline, "redline", "redline in [0, 1)")
	fs.Var(concurrency, "concurrency", "concurrency limit")
	health := fs.String("health", "", "ok, auth_failed, or degraded")
	var windows, models, addModels, removeModels stringsFlag
	clearWindows := fs.Bool("clear-windows", false, "clear configured quota windows and stale quota-block last_error")
	dryRun := fs.Bool("dry-run", false, "preview only from an existing checkpointed database; never write")
	expected := fs.String("if-models", "", "apply only the add/remove edit approved by the preview token")
	fs.Var(&windows, "window", "name:rule or name:rule:token-limit")
	fs.Var(&models, "model", "replace the entire model list (repeatable)")
	fs.Var(&addModels, "add-model", "append a model if absent (repeatable)")
	fs.Var(&removeModels, "remove-model", "remove an existing model (repeatable)")
	if modelChangeArgs(fs, args) {
		args = hoistFlags(fs, args)
	}
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if flagSeen(fs, "clear-windows") && (fs.NArg() > 1 || (flagSeen(fs, "id") && fs.NArg() != 0)) {
		extra := fs.Arg(0)
		if !flagSeen(fs, "id") && fs.NArg() > 1 {
			extra = fs.Arg(1)
		}
		fmt.Fprintf(stderr, "unexpected argument %q; boolean flags like --clear-windows require --clear-windows=false instead of a separate value\n", extra)
		return 2
	}
	if *id == "" && fs.NArg() == 1 {
		*id = fs.Arg(0)
	}
	if *id == "" {
		fmt.Fprintln(stderr, "channel set requires --id")
		return 2
	}
	if flagSeen(fs, "dry-run") || flagSeen(fs, "if-models") || len(addModels) > 0 || len(removeModels) > 0 {
		if (flagSeen(fs, "dry-run") && !*dryRun) || (*dryRun && flagSeen(fs, "if-models")) {
			fmt.Fprintln(stderr, "use --dry-run to preview or --if-models to apply, not both")
			return 2
		}
		if fs.NArg() > 1 || (flagSeen(fs, "id") && fs.NArg() != 0) {
			fmt.Fprintln(stderr, "supply exactly one channel id")
			return 2
		}
		for _, unrelated := range []string{"runner", "engine-profile", "family", "redline", "concurrency", "health", "window", "clear-windows"} {
			if flagSeen(fs, unrelated) {
				fmt.Fprintf(stderr, "--%s cannot be mixed with a model preview or add/remove edit\n", unrelated)
				return 2
			}
		}
		return channelModelChange(home, asJSON, *dryRun, *id, *expected,
			modelEdit{replace: models, add: addModels, remove: removeModels}, stdout, stderr)
	}
	if *clearWindows && flagSeen(fs, "window") {
		fmt.Fprintln(stderr, "--clear-windows cannot be combined with --window")
		return 2
	}
	applyCommandProxy(home, stderr)
	requestedHealth := model.Health(strings.TrimSpace(*health))
	deactivationOnly := requestedHealth == model.HealthDegraded || requestedHealth == model.HealthAuthFailed
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "id" && f.Name != "health" && f.Name != "json" {
			deactivationOnly = false
		}
	})
	dir, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var db *store.Store
	if deactivationOnly {
		db, err = store.Open(filepath.Join(dir, "cardex.db"))
	} else {
		db, err = openStoreForWrite(home)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	var ch model.Channel
	var notes []string
	exit := 1
	invalidSet := func(reason string) error {
		exit = 2
		return errors.New(reason)
	}
	err = db.WithWriteTx(context.Background(), func(ctx context.Context) error {
		ch, err = db.GetChannel(ctx, *id)
		missing := errors.Is(err, sql.ErrNoRows)
		if err != nil && !missing {
			return err
		}
		healthChanged := false
		save := func() error {
			if healthChanged {
				if err := loop.AppendHealthRecoveryTx(ctx, db, ch.ID, time.Now().UTC(), model.ModelHealthRecoveryEvent{Action: "cleared"}); err != nil {
					return err
				}
			}
			if missing {
				return db.CreateChannel(ctx, &ch)
			}
			return db.UpdateChannel(ctx, &ch)
		}
		previouslyCompatible := runner.IsCompatibleBinding(ch.EngineProfile)
		previousBindingID := runner.CompatibleBindingID(ch.EngineProfile)
		// Disabling is always safe: a broken config or credential must not
		// prevent the operator from taking this identity out of routing.
		if previouslyCompatible && deactivationOnly {
			healthChanged = true
			ch.Health = requestedHealth
			if requestedHealth == model.HealthDegraded {
				ch.LastError = model.MarkManualDegraded(ch.LastError)
			}
			return save()
		}
		if missing {
			raw := strings.TrimSpace(*runnerName)
			val := model.RunnerName(raw)
			if raw == "" || val == model.RunnerFake {
				return invalidSet("--runner is required when creating a channel")
			}
			if !val.Valid() {
				notes = append(notes, "runner "+*runnerName)
				val = model.RunnerGrok
			}
			ch = model.Channel{ID: *id, Health: model.HealthOK, Runner: val}
		} else if flagSeen(fs, "runner") {
			val := model.RunnerName(strings.TrimSpace(*runnerName))
			if val.Valid() && val != "" {
				ch.Runner = val
			} else {
				notes = append(notes, "runner "+*runnerName)
			}
		}
		if flagSeen(fs, "engine-profile") {
			name := strings.TrimSpace(*engineProfile)
			if name == "" {
				return invalidSet("engine profile name is empty")
			}
			ch.EngineProfile = name
		}
		if flagSeen(fs, "family") {
			name := strings.TrimSpace(*family)
			if err := runner.ValidateChannelFamily(name); err != nil {
				return invalidSet(err.Error())
			}
			ch.Family = name
		}
		if flagSeen(fs, "redline") {
			if len(redline.bad) > 0 {
				return invalidSet("invalid redline: must be a finite number in [0, 1)")
			}
			if !redline.ok {
				return invalidSet("invalid redline: must be a finite number in [0, 1)")
			}
			if err := model.ValidateRedline(redline.f64); err != nil {
				return invalidSet(err.Error())
			}
			ch.Redline = redline.f64
		}
		if concurrency.ok {
			ch.Concurrency = concurrency.n
		}
		notes = append(notes, concurrency.bad...)
		if flagSeen(fs, "health") {
			val := model.Health(strings.TrimSpace(*health))
			if val.Valid() {
				healthChanged = true
				ch.Health = val
				if val == model.HealthDegraded {
					ch.LastError = model.MarkManualDegraded(ch.LastError)
				}
				if val == model.HealthOK {
					ch.LastError = model.ClearHealthScope(ch.LastError)
				}
			} else {
				notes = append(notes, "health "+*health)
				if !ch.Health.Valid() {
					ch.Health = model.HealthOK
				}
			}
		}
		if flagSeen(fs, "model") {
			ch.Models = models
		}
		if *clearWindows {
			ch.QuotaWindows = []model.QuotaWindow{}
			scope, scopedModels, diagnostic := model.SplitHealthScope(ch.LastError)
			if strings.HasPrefix(diagnostic, "quota blocked until ") {
				ch.LastError = model.JoinHealthScope(scope, scopedModels, "")
			}
		} else if flagSeen(fs, "window") {
			parsed, bad := splitWindows(windows)
			notes = append(notes, bad...)
			if len(parsed) > 0 {
				ch.QuotaWindows = parsed
			}
		}
		if ch.Health == "" {
			ch.Health = model.HealthOK
		}
		if missing || previouslyCompatible || flagSeen(fs, "engine-profile") || flagSeen(fs, "family") ||
			(flagSeen(fs, "runner") && ch.EngineProfile != "") {
			others, err := db.ListChannels(ctx)
			if err != nil {
				return err
			}
			// Store-only rows omit the active config seed on unapproved homes.
			// First identify compatible bindings, then check the exact current
			// positioning snapshot within this channel update.
			projects, err := db.ListProjects(ctx)
			if err != nil {
				return err
			}
			var managedRoots []string
			for _, project := range projects {
				managedRoots = append(managedRoots, project.RepoPath)
				if project.WorktreeRoot != "" {
					managedRoots = append(managedRoots, project.WorktreeRoot)
				}
			}
			next, err := runner.ValidateChannelBinding(dir, ch, others, nil, managedRoots...)
			if err != nil {
				return invalidSet(err.Error())
			}
			ch = next
			if runner.IsCompatibleBinding(ch.EngineProfile) {
				rows, err := positioning.Inspect(dir, db).Current(ctx)
				if err != nil {
					return err
				}
				if err := model.ValidateCompatiblePositioning(ch, rows); err != nil {
					return invalidSet(err.Error())
				}
			}
		}
		if previouslyCompatible && !runner.IsCompatibleBinding(ch.EngineProfile) {
			return invalidSet("an api channel cannot be converted to a legacy channel; use a different channel id")
		}
		if runner.IsCompatibleBinding(ch.EngineProfile) {
			if len(notes) != 0 {
				return invalidSet("api channel has invalid options; no changes applied")
			}
			if flagSeen(fs, "model") {
				for _, name := range models {
					if strings.TrimSpace(name) == "" {
						return invalidSet("api channel model id is empty")
					}
				}
			}
			if flagSeen(fs, "health") && ch.Health == model.HealthOK {
				return invalidSet(model.CompatibleRuntimeHold)
			}
			if previousBindingID != runner.CompatibleBindingID(ch.EngineProfile) {
				if previouslyCompatible && !flagSeen(fs, "engine-profile") && !flagSeen(fs, "model") && !flagSeen(fs, "family") {
					return invalidSet("api channel profile changed; explicitly stage it with --engine-profile")
				}
			}
			if ch.Health == model.HealthOK {
				healthChanged = true
				ch.Health = model.HealthDegraded
				ch.LastError = model.MarkManualDegraded(ch.LastError)
			}
		}
		return save()
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exit
	}
	return finishSoft(stdout, stderr, asJSON, notes, ch, ch.ID+"\t"+string(ch.Runner))
}

func splitWindows(raw []string) ([]model.QuotaWindow, []string) {
	var good []model.QuotaWindow
	var bad []string
	for _, item := range raw {
		parsed, err := parseWindows([]string{item})
		if err != nil {
			bad = append(bad, "window "+item)
			continue
		}
		good = append(good, parsed...)
	}
	return good, bad
}

func parseWindows(raw []string) ([]model.QuotaWindow, error) {
	out := make([]model.QuotaWindow, 0, len(raw))
	for _, item := range raw {
		parts := strings.Split(item, ":")
		if len(parts) < 1 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("window %q needs a name", item)
		}
		w := model.QuotaWindow{Name: parts[0]}
		if len(parts) > 1 {
			w.ResetRule = parts[1]
		}
		if len(parts) > 2 && parts[2] != "" {
			n, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("window %q token limit: %w", item, err)
			}
			w.LimitTokens = n
		}
		out = append(out, w)
	}
	return out, nil
}

var runCompatibleProbe = runner.ProbeCompatible

func channelCheck(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel check", "report channel sign-in, tier, redline, and window problems with suggestions", "no command arguments for local checks; [--probe --channel ID --model ID --confirm-possible-charge] --json", stdout, stderr)
	probe := fs.Bool("probe", false, "send one minimal Anthropic-compatible Messages request")
	channelID := fs.String("channel", "", "one staged compatible channel")
	modelID := fs.String("model", "", "one exact model offered by that channel")
	acceptCharge := fs.Bool("confirm-possible-charge", false, "explicitly authorize the single probe, which may incur a charge")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	hasProbeFlags := flagSeen(fs, "probe") || flagSeen(fs, "channel") || flagSeen(fs, "model") || flagSeen(fs, "confirm-possible-charge")
	if hasProbeFlags && (!*probe || !*acceptCharge || strings.TrimSpace(*channelID) == "" ||
		strings.TrimSpace(*modelID) == "" || fs.NArg() != 0) {
		fmt.Fprintln(stderr, "a probe requires --probe --channel ID --model ID --confirm-possible-charge")
		return 2
	}
	resolved, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	db, err := openStore(resolved)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	if *probe {
		if refuseManagedCardWrite(stderr) {
			return 2
		}
		ctx := context.Background()
		ch, err := db.GetChannel(ctx, *channelID)
		if err != nil {
			fmt.Fprintln(stderr, "compatible channel not found")
			return 1
		}
		projects, err := db.ListProjects(ctx)
		if err != nil {
			fmt.Fprintln(stderr, "compatible channel workspace boundary unavailable")
			return 1
		}
		var roots []string
		for _, project := range projects {
			roots = append(roots, project.RepoPath)
			if project.WorktreeRoot != "" {
				roots = append(roots, project.WorktreeRoot)
			}
		}
		receipt := runCompatibleProbe(ctx, resolved, ch, *modelID, roots)
		line := fmt.Sprintf("channel=%q endpoint=%q requested_model=%q returned_model=%q model_source=%s status=%s attempted=%t",
			receipt.Channel, receipt.Endpoint, receipt.RequestedModel, receipt.ReturnedModel, receipt.ModelSource, receipt.Status, receipt.Attempted)
		if code := emit(stdout, asJSON, receipt, line); code != 0 {
			return code
		}
		if receipt.Status != "ok" {
			return 1
		}
		return 0
	}
	items, recovery := inspectChannelFindings(db, resolved, true)
	diagnostics := configDiagnostics(loop.LoadConfig(resolved))
	if asJSON {
		findings := make([]map[string]string, 0, len(items))
		for _, item := range items {
			findings = append(findings, map[string]string{"problem": item.problem, "suggestion": item.suggestion})
		}
		return writeJSON(stdout, struct {
			routeConfigDiagnostics
			Findings       []map[string]string             `json:"findings"`
			HealthRecovery model.ChannelHealthRecoveryView `json:"health_recovery,omitempty"`
		}{diagnostics, findings, recovery})
	}
	writeHealthRecovery(stdout, recovery)
	diagnostics.writeWarnings(stdout)
	for _, item := range items {
		fmt.Fprintf(stdout, "problem: %s\nsuggestion: %s\n", item.problem, item.suggestion)
	}
	return 0
}

const routeGroupUsage = `route — inspect routes and manage dispatch profiles
purpose: explain and simulate routing or switch the global dispatch profile in config.json

parameters:
  explain <card> --json
  simulate <card> [--policy current|soft|full|balanced] [--json]
  profile show [--json] | set <name> | clear
  shadow-report [--since 7d] [--compare <from>..<to>] [--json]
  shadow        alias of shadow-report
`

func cmdRoute(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, routeGroupUsage) {
		return 0
	}
	switch args[0] {
	case "profile":
		return routeProfile(home, asJSON, args[1:], stdout, stderr)
	case "simulate":
		return simulateWithDiagnostics(home, asJSON, args[1:], stdout, stderr)
	case "shadow-report", "shadow":
		return routeShadowReport(home, asJSON, args[1:], stdout, stderr)
	case "explain":
	default:
		fmt.Fprintf(stderr, "unknown route verb %q\n", args[0])
		return 2
	}
	fs := newFlagSet("route explain", "print the attempt's stored route reason: candidates, filtered reasons, and scores", "<card> --json", stdout, stderr)
	if code, ok := parseSet(fs, args[1:]); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "route explain <card>")
		return 2
	}
	cardID := fs.Arg(0)
	var result routeExplanation
	err := inspectRoutes(home, func(dir string, db *store.Store) error {
		var err error
		result, err = explainRoute(dir, db, cardID, !asJSON)
		return err
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !asJSON {
		fmt.Fprintf(stdout, "card %s\n", cardID)
	}
	code := writeJSON(stdout, result)
	if !asJSON && code == 0 {
		writeHealthRecovery(stdout, result.HealthRecovery)
		writeRouteDiagnostics(stdout, result.routeConfigDiagnostics, result.Current)
		writeBalanceExplain(stdout, result.RouteReason)
		if result.note != "" {
			fmt.Fprintln(stdout, result.note)
		}
	}
	return code
}

// Keep the simulator's flag handling and route selection intact. Enrich its
// JSON view at the CLI boundary without adding fields to stored route reasons.
func simulateWithDiagnostics(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	var raw bytes.Buffer
	code := routeSimulate(home, true, args, &raw, stderr)
	if code != 0 || !bytes.HasPrefix(raw.Bytes(), []byte("{")) {
		// Usage and flag errors are plain text.
		_, _ = raw.WriteTo(stdout)
		return code
	}
	var result struct {
		sched.RouteSimulation
		routeConfigDiagnostics
		Signals []routeSubscription `json:"signals,omitempty"`
	}
	if err := json.Unmarshal(raw.Bytes(), &result.RouteSimulation); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	err := inspectRoutes(home, func(dir string, db *store.Store) error {
		channels, err := db.ListChannels(context.Background())
		if err != nil {
			return err
		}
		cfg := loop.LoadConfig(dir)
		result.routeConfigDiagnostics = configDiagnostics(cfg)
		result.Signals = routeSubscriptions(dir, cfg, channels, result.RouteSimulation.Signals)
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !asJSON {
		fmt.Fprintf(stdout, "card %s  tier %s  kind %s  status %s  path %s\n", result.Card, result.Tier, result.Kind, result.Status, result.Path)
	}
	code = writeJSON(stdout, result)
	if !asJSON && code == 0 {
		writeHealthRecovery(stdout, result.HealthRecovery)
		writeRouteDiagnostics(stdout, result.routeConfigDiagnostics, result.Signals)
		if result.Current != nil {
			writeBalanceExplain(stdout, result.Current.Reason)
		}
	}
	return code
}

func routeProfile(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	const usage = "route profile show [--json] | set <name> | clear\n"
	if groupHelp(stdout, args, usage) {
		return 0
	}
	name := ""
	switch {
	case len(args) == 2 && args[0] == "set" && strings.TrimSpace(args[1]) != "":
		name = strings.TrimSpace(args[1])
	case len(args) == 1 && (args[0] == "show" || args[0] == "clear"):
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	dir, err := resolveHome(home)
	if err == nil && args[0] != "show" {
		err = loop.SetActiveProfile(dir, name)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	cfg := loop.LoadConfig(dir)
	status := cfg.DispatchProfile(cfg.ActiveProfile).Status(time.Now())
	if cfg.DispatchProfiles == nil {
		cfg.DispatchProfiles = map[string]loop.DispatchProfileConfig{}
	}
	if asJSON {
		return writeJSON(stdout, map[string]any{
			"active_profile": cfg.ActiveProfile, "status": status, "dispatch_profiles": cfg.DispatchProfiles,
		})
	}
	fmt.Fprintf(stdout, "active_profile=%s status=%s\n", cfg.ActiveProfile, status)
	if args[0] == "show" {
		return writeJSON(stdout, cfg.DispatchProfiles)
	}
	return 0
}

type routeExplanation struct {
	HealthRecovery model.ChannelHealthRecoveryView `json:"health_recovery,omitempty"`

	model.RouteReason
	routeConfigDiagnostics
	Comparison          *model.ComparisonResult                      `json:"comparison_result,omitempty"`
	Metering            *apiusage.View                               `json:"api_metering,omitempty"`
	Current             []routeSubscription                          `json:"current_subscription,omitempty"`
	CurrentProfile      *model.ProfileRouteRecord                    `json:"current_profile,omitempty"`
	RedlineMode         string                                       `json:"subscription_redline_mode,omitempty"`
	CurrentRuleHits     []model.SubscriptionRuleHit                  `json:"current_subscription_rule_hits,omitempty"`
	CurrentPoolRefusals []model.FilteredCandidate                    `json:"current_pool_refusals,omitempty"`
	SuspectedPools      map[string][]quota.SuspectedExhaustionStatus `json:"suspected_exhaustion_by_channel,omitempty"`
	note                string
}

func explainRoute(home string, db *store.Store, cardID string, text bool) (routeExplanation, error) {
	ctx := context.Background()
	if _, err := db.GetCard(ctx, cardID); err != nil {
		return routeExplanation{}, err
	}
	attempts, err := db.ListAttempts(ctx, cardID)
	if err != nil {
		return routeExplanation{}, err
	}
	out := routeExplanation{RouteReason: model.RouteReason{
		Candidates: []model.RouteCandidate{},
		Filtered:   []model.FilteredCandidate{},
		Scores:     []model.RouteScore{},
	}}
	if len(attempts) > 0 {
		best := attempts[0]
		for _, attempt := range attempts[1:] {
			if attempt.Index >= best.Index {
				best = attempt
			}
		}
		out.RouteReason = best.RouteReason
		if e, meteringErr := db.GetAPIAttemptMetering(ctx, best); meteringErr == nil && e != nil {
			v := e.View()
			out.Metering = &v
		}
		if best.StrictComparison() {
			out.Comparison, err = db.GetStrictComparisonResult(ctx, best.ID)
			if err != nil {
				return out, err
			}
		}
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return out, err
	}
	cfg := loop.LoadConfig(home)
	out.routeConfigDiagnostics = configDiagnostics(cfg)
	out.Current = routeSubscriptions(home, cfg, channels, nil)
	for _, ch := range channels {
		if states := quota.SuspectedExhaustions(home, quota.PoolForChannel(home, ch)); len(states) > 0 {
			if out.SuspectedPools == nil {
				out.SuspectedPools = make(map[string][]quota.SuspectedExhaustionStatus)
			}
			out.SuspectedPools[ch.ID] = states
		}
	}
	simulation, simErr := (&sched.Runner{Home: home}).SimulateRoute(ctx, db, cardID, "current")
	if simErr == nil {
		out.HealthRecovery = simulation.HealthRecovery
		out.CurrentPoolRefusals = simulation.PoolRefusals
		if simulation.Current != nil {
			if len(attempts) == 0 {
				out.RouteReason = simulation.Current.Reason
			} else {
				out.CurrentProfile = simulation.Current.Reason.Profile
			}
			out.CurrentRuleHits = simulation.Current.Reason.SubscriptionRules
			for _, f := range simulation.Current.Reason.Filtered {
				if f.Reason == route.ReasonExhaustionPool && !slices.Contains(out.CurrentPoolRefusals, f) {
					out.CurrentPoolRefusals = append(out.CurrentPoolRefusals, f)
				}
			}
			if len(attempts) == 0 && simulation.Current.Route.Speed != "" {
				if out.Dispatch == nil {
					out.Dispatch = &model.RouteDispatch{}
				}
				out.Dispatch.Speed = simulation.Current.Route.Speed
			}
		}
	}
	if len(out.Current) > 0 {
		out.RedlineMode = cfg.SubscriptionRouting.RedlineMode
	}
	if text {
		out.note = lastNoCandidate(db, cardID)
	}
	return out, nil
}

// lastNoCandidate is the newest scheduler note on why the card was not dispatched.
func lastNoCandidate(db *store.Store, cardID string) string {
	events, err := db.ListEvents(context.Background(), "card:"+cardID)
	if err != nil {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != sched.EventRouteNoCandidate {
			continue
		}
		var ex struct {
			Reason string `json:"reason"`
			Hint   string `json:"hint"`
		}
		if json.Unmarshal(events[i].Data, &ex) != nil {
			return ""
		}
		out := "not dispatched (" + events[i].TS.Local().Format("2006-01-02 15:04:05") + "): " + ex.Reason
		if ex.Hint != "" {
			out += "\nnext step: " + ex.Hint
		}
		return out
	}
	return ""
}

const positioningGroupUsage = `positioning — show and approve the model positioning table
purpose: show, propose, list proposals, approve, or reject. approve and reject call positioning.Store
the scheduler routes only from an approved table; a fresh install gets a starter proposal to approve

parameters:
  show        --json
  propose     [--file <json>] --json
  proposals   --json
  approve     <id>
  reject      <id>
`

func cmdPositioning(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, positioningGroupUsage) {
		return 0
	}
	switch args[0] {
	case "show":
		return positioningShow(home, asJSON, args[1:], stdout, stderr)
	case "propose":
		return positioningPropose(home, asJSON, args[1:], stdout, stderr)
	case "proposals":
		return positioningProposals(home, asJSON, args[1:], stdout, stderr)
	case "approve":
		return positioningDecide(home, true, args[1:], stdout, stderr)
	case "reject":
		return positioningDecide(home, false, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown positioning verb %q\n", args[0])
		return 2
	}
}

func openPositioning(home string, forWrite bool) (*positioning.Home, error) {
	dir, err := resolveHome(home)
	if err != nil {
		return nil, err
	}
	if forWrite {
		return positioning.OpenForWrite(dir)
	}
	return positioning.Open(dir)
}

func positioningShow(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("positioning show", "show the current positioning table from positioning.Store", "--json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	h, err := openPositioning(home, false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer h.Close()
	rows, err := h.Current(context.Background())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, rows)
	}
	for _, row := range rows {
		fmt.Fprintf(stdout, "%s\t%s\n", row.ID, row.Model)
	}
	if approved, err := h.Approved(context.Background()); err == nil && !approved {
		fmt.Fprintln(stderr, unapprovedHint(h))
	}
	return 0
}

// unapprovedHint says the table is not routed yet and how to approve one.
func unapprovedHint(h *positioning.Home) string {
	pending, err := h.Pending()
	if err == nil && len(pending) > 0 {
		id := pending[len(pending)-1].ID
		return "note: no positioning is approved yet, so no card will be dispatched. approve the pending proposal: cardex positioning approve " + id
	}
	return "note: no positioning is approved yet, so no card will be dispatched. run: cardex positioning propose, then cardex positioning approve <id>"
}

func positioningPropose(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("positioning propose", "write a proposal: the starter table (config.json seed, else one row per channel model) or a JSON file", "--file --json", stdout, stderr)
	file := fs.String("file", "", "JSON file: an array of positioning rows or {\"positioning\": [...]}")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	h, err := openPositioning(home, false)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer h.Close()
	ctx := context.Background()
	var entries []model.Positioning
	if *file != "" {
		entries, err = readPositioningFile(*file)
	} else {
		var chans []model.Channel
		chans, err = h.Channels(ctx)
		if err == nil {
			entries, err = h.StarterEntriesFiltered(chans, positioningManualOnlyFilter(home))
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if len(entries) == 0 {
		fmt.Fprintln(stderr, "nothing to propose: add a channel with a model first (cardex channel set -id <id> -runner <runner> -model <model>)")
		return 1
	}
	p, err := h.Propose(ctx, entries)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, map[string]any{"id": p.ID, "entries": p.Entries, "diff": p.Diff, "approve": "cardex positioning approve " + p.ID})
	}
	fmt.Fprintf(stdout, "proposal %s\n", p.ID)
	for _, row := range p.Entries {
		kinds := "all"
		if len(row.Kinds) > 0 {
			parts := make([]string, len(row.Kinds))
			for i, k := range row.Kinds {
				parts[i] = string(k)
			}
			kinds = strings.Join(parts, ",")
		}
		fmt.Fprintf(stdout, "  %s\tfamily=%s\ttiers=%s\tkinds=%s\tpref=%d\n", row.Model, row.Family, joinTierList(row.Tiers), kinds, row.Preference)
	}
	fmt.Fprintf(stdout, "approve with: cardex positioning approve %s\n", p.ID)
	return 0
}

func joinTierList(tiers []model.Tier) string {
	parts := make([]string, 0, len(tiers))
	for _, t := range tiers {
		parts = append(parts, string(t))
	}
	return strings.Join(parts, ",")
}

func readPositioningFile(path string) ([]model.Positioning, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rows []model.Positioning
	if err := json.Unmarshal(body, &rows); err == nil {
		return rows, nil
	}
	var wrapped struct {
		Positioning []model.Positioning `json:"positioning"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("%s: want a JSON array of positioning rows or {\"positioning\": [...]}: %v", path, err)
	}
	return wrapped.Positioning, nil
}

func positioningProposals(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("positioning proposals", "list proposal files written by positioning.Store", "--json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	dir, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	items, err := readProposals(dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, item := range items {
		fmt.Fprintf(stdout, "%s\t%s\n", item.ID, paintStatus(stdout, false, item.Status))
	}
	return 0
}

type storedProposal struct {
	TierConvention string              `json:"tier_convention,omitempty"`
	ID             string              `json:"id"`
	Entries        []model.Positioning `json:"entries"`
	Diff           string              `json:"diff"`
	Status         string              `json:"status"`
}

func readProposals(home string) ([]storedProposal, error) {
	dir := filepath.Join(home, "positioning", "proposals")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []storedProposal{}, nil
		}
		return nil, err
	}
	out := []storedProposal{}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			return nil, err
		}
		var item storedProposal
		if err := json.Unmarshal(body, &item); err != nil {
			return nil, err
		}
		if item.TierConvention == positioning.ProposalTierWire {
			item.Entries = positioning.TranslateProposalWireTiers(item.Entries)
		} else if item.Status == "" || item.Status == "proposed" {
			item.Status = "legacy_reproposal_required"
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func positioningDecide(home string, approve bool, args []string, stdout, stderr io.Writer) int {
	name := "reject"
	purpose := "reject a proposal through positioning.Store"
	if approve {
		name = "approve"
		purpose = "approve a proposal through positioning.Store and make it current"
	}
	fs := newFlagSet("positioning "+name, purpose, "<id>", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "positioning %s <id>\n", name)
		return 2
	}
	h, err := openPositioning(home, approve)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer h.Close()
	id := fs.Arg(0)
	if approve {
		err = h.Approve(context.Background(), id)
	} else {
		err = h.Reject(context.Background(), id)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, name+" "+id)
	return 0
}

const scheduleGroupUsage = `schedule — list schedules, run a template or built-in job, or view a report
purpose: built-in jobs are usage_import and model_check (model_check may consume provider quota)

parameters:
  list --json
  run <name> --json
  report <job> --json
`

func cmdSchedule(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	if groupHelp(stdout, args, scheduleGroupUsage) {
		return 0
	}
	switch args[0] {
	case "list":
		return scheduleList(home, asJSON, args[1:], stdout, stderr)
	case "run":
		return scheduleRun(home, asJSON, args[1:], stdout, stderr)
	case "report":
		return scheduleReport(home, asJSON, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown schedule verb %q\n", args[0])
		return 2
	}
}

type scheduleFile struct {
	TierConvention string          `json:"tier_convention"`
	Schedules      []scheduleEntry `json:"schedules"`
}

type scheduleEntry struct {
	tierConvention string
	Name           string       `json:"name"`
	Every          string       `json:"every"`
	Cron           string       `json:"cron"`
	CronLite       string       `json:"cron-lite"`
	Template       cardTemplate `json:"card_template"`
}

type cardTemplate struct {
	Objective  string   `json:"objective"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Tier       string   `json:"tier"`
	Acceptance []string `json:"acceptance"`
	Requires   []string `json:"requires"`
}

func loadSchedules(home string) ([]scheduleEntry, string, error) {
	dir, err := resolveHome(home)
	if err != nil {
		return nil, "", err
	}
	body, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, dir, nil
		}
		return nil, dir, err
	}
	var file scheduleFile
	if err := json.Unmarshal(body, &file); err != nil {
		return nil, dir, nil
	}
	for i := range file.Schedules {
		file.Schedules[i].tierConvention = file.TierConvention
	}
	return file.Schedules, dir, nil
}

func scheduleList(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("schedule list", "print configured schedule names", "--json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	items, dir, err := loadSchedules(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	names := []string{}
	for _, item := range items {
		if strings.TrimSpace(item.Name) != "" {
			names = append(names, item.Name)
		}
	}
	jobs := loop.LoadConfig(dir).ScheduledJobs
	for _, job := range []struct {
		name    string
		enabled bool
	}{
		{sched.UsageImportJob, jobs.UsageImport.Enabled},
		{sched.ModelCheckJob, jobs.ModelCheck.Enabled},
	} {
		if job.enabled && !slices.Contains(names, job.name) {
			names = append(names, job.name)
		}
	}
	if asJSON {
		return writeJSON(stdout, names)
	}
	for _, name := range names {
		fmt.Fprintln(stdout, name)
	}
	return 0
}

func scheduleRun(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("schedule run", "enqueue one template card or run a built-in job (model_check can consume quota)", "<name> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "schedule run <name>")
		return 2
	}
	name := fs.Arg(0)
	items, dir, err := loadSchedules(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var entry *scheduleEntry
	for i := range items {
		if items[i].Name == name {
			entry = &items[i]
			break
		}
	}
	if entry == nil {
		if sched.NativeJob(name) {
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			report, err := sched.RunNativeSchedule(ctx, dir, name)
			if err != nil {
				fmt.Fprintln(stderr, "built-in schedule could not run")
				return 1
			}
			return emitNativeReport(stdout, report, asJSON)
		}
		fmt.Fprintf(stderr, "unknown schedule %q\n", name)
		return 1
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	card, err := enqueueTemplate(context.Background(), db, *entry)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, card, card.ID+"\t"+card.Title)
}

func scheduleReport(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("schedule report", "view the last built-in job report without running it", "<job> --json", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 || !sched.NativeJob(fs.Arg(0)) {
		fmt.Fprintln(stderr, "schedule report <usage_import|model_check>")
		return 2
	}
	dir, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	report, err := sched.ReadNativeReport(dir, fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, "no readable built-in schedule report")
		return 1
	}
	return emitNativeReport(stdout, report, asJSON)
}

func emitNativeReport(stdout io.Writer, report sched.NativeReport, asJSON bool) int {
	if asJSON {
		return writeJSON(stdout, report)
	}
	fmt.Fprintf(stdout, "%s\t%s\n", report.Job, report.At.Format(time.RFC3339))
	for _, item := range report.Results {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", item.Provider, item.Channel, item.Model, item.Status)
	}
	return 0
}

func enqueueTemplate(ctx context.Context, db *store.Store, entry scheduleEntry) (model.Card, error) {
	tmpl := entry.Template
	tierLabel, err := model.TierFromConvention(model.Tier(strings.TrimSpace(tmpl.Tier)), entry.tierConvention)
	if err != nil {
		return model.Card{}, err
	}
	tmpl.Tier = string(tierLabel)
	objID := strings.TrimSpace(tmpl.Objective)
	if objID == "" {
		objs, err := db.ListObjectives(ctx, "")
		if err != nil {
			return model.Card{}, err
		}
		for _, obj := range objs {
			if obj.Status == model.ObjectiveActive {
				objID = obj.ID
				break
			}
		}
	}
	if objID == "" {
		return model.Card{}, fmt.Errorf("schedule %s has no objective", entry.Name)
	}
	kind := model.CardKind(tmpl.Kind)
	if !kind.Valid() || kind == "" {
		kind = model.KindRanking
	}
	tier := model.Tier(tmpl.Tier)
	if tier == "" {
		tier = model.DefaultTier(kind)
	}
	title := tmpl.Title
	if title == "" {
		title = entry.Name
	}
	id, err := newID("sch")
	if err != nil {
		return model.Card{}, err
	}
	card := model.Card{
		ID: id, Objective: objID, Kind: kind, Title: title, Body: tmpl.Body,
		Tier: tier, Status: model.CardReady, Acceptance: tmpl.Acceptance,
		Requires: append([]string(nil), tmpl.Requires...),
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		return model.Card{}, err
	}
	return card, nil
}

func cmdScorecard(home string, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("scorecard", "print scorecard.Compute rows, or the package error when Compute cannot aggregate", "no command arguments", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	dir := home
	if resolved, err := resolveHome(home); err == nil {
		dir = resolved
	}
	rows, err := scorecard.Compute(context.Background(), dir)
	if err != nil {
		fmt.Fprintln(stdout, err.Error())
		return 1
	}
	return writeJSON(stdout, rows)
}

func cmdHost(home string, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("host", "run host.Run for one attempt id. an unknown attempt fails before any provider CLI starts", "<attempt-id>", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "host <attempt-id>")
		return 2
	}
	if refuseManagedRuntimeStart(stderr) {
		return 2
	}
	dir, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := host.Run(host.WithWorkspace(context.Background(), workspace.Git{}), dir, fs.Arg(0)); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, "host finished "+fs.Arg(0))
	return 0
}

func cmdImport(home string, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("import-legacy", "read a v1 home and map its tasks into this v2 home. the v1 tree is not written", "<v1-home>", stdout, stderr)
	dry := fs.Bool("dry-run", false, "print v1 status counts, v2 placement counts, and unparsed entries without writing v2 rows")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "import-legacy [--dry-run] <v1-home>")
		return 2
	}
	v2 := ""
	if !*dry {
		dir, err := resolveHome(home)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		v2 = dir
	}
	report, err := importer.Import(context.Background(), v2, fs.Arg(0), *dry)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	printImportReport(stdout, report)
	return 0
}

func printImportReport(stdout io.Writer, report importer.Report) {
	var v1Keys, v2Keys []string
	for key := range report.Counts {
		switch {
		case strings.HasPrefix(key, "v1:"):
			v1Keys = append(v1Keys, key)
		case strings.HasPrefix(key, "v2:"):
			v2Keys = append(v2Keys, key)
		}
	}
	sort.Strings(v1Keys)
	sort.Strings(v2Keys)
	for _, key := range v1Keys {
		fmt.Fprintf(stdout, "v1 %s %d\n", strings.TrimPrefix(key, "v1:"), report.Counts[key])
	}
	for _, key := range v2Keys {
		fmt.Fprintf(stdout, "v2 %s %d\n", strings.TrimPrefix(key, "v2:"), report.Counts[key])
	}
	for _, line := range report.Unparsed {
		fmt.Fprintf(stdout, "unparsed: %s\n", line)
	}
	for _, line := range report.Notes {
		fmt.Fprintf(stdout, "note: %s\n", line)
	}
}

func positioningManualOnlyFilter(home string) func(channelID, modelName string) bool {
	cfg := loop.LoadConfig(home).SubscriptionRouting
	if len(cfg.ManualOnlyModels) == 0 {
		return nil
	}
	return func(_, modelName string) bool { return cfg.ManualOnly(modelName) }
}
