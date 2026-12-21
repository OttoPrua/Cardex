//go:build linux

package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

const spikeRequestedModel = "spike-fixture-model"
const spikeAcceptanceMarker = "spike-independent-acceptance"

func requireOfflineSpikeFixture(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("CARDEX_SPIKE_TEST_BINARY")
	if binary == "" {
		t.Skip("run with spike-red/run-spike-e2e.sh (outbound-denied, fresh HOME, and exact candidate binary)")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("CARDEX_SPIKE_TEST_BINARY must be an absolute path")
	}
	for _, family := range []int{syscall.AF_UNIX, syscall.AF_INET, syscall.AF_INET6} {
		fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("offline guard does not deny socket family %d: %v", family, err)
		}
	}
	if _, err := os.Stat(binary); err != nil {
		t.Fatal(err)
	}
	return binary
}

const fakeSpikeCursor = `#!/bin/sh
set -eu
casefile="$(dirname "$0")/case"
receipt="$(dirname "$0")/receipt"
scenario=$(cat "$casefile")
route=''
print=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --model) route="$2"; shift ;;
    --print) print='print' ;;
  esac
  shift
done
[ "$route" = spike-fixture-model ] && [ "$print" = print ]
printf '%s %s %s\n' "$$" "$(date +%s%N)" "$route" >> "$receipt"
case "$scenario" in
  deadline|canceled|lost-host)
    # The fallback is longer than the observation window. If supervision
    # regresses, the test fails but leaves no indefinite fixture processes.
    sleep 20 &
    printf '%s\n' "$!" > "$receipt.child"
    sleep 20
    ;;
esac
case "$scenario" in
  post-*|acceptance-fails|positive|legacy-post)
    printf '## 结论\nsynthetic offline spike result\n' > .cardex-result.md
    printf 'adequate evidence\n' > evidence.txt
    ;;
  invalid-result)
    printf '## not a result heading\nsynthetic offline artifact\n' > .cardex-result.md
    printf 'adequate evidence\n' > evidence.txt
    ;;
esac
case "$scenario" in
  *-timeout)
    printf '%s\n' '{"type":"error","error":"context deadline exceeded"}'
    exit 23 ;;
  *-transport|legacy-post)
    printf '%s\n' '{"type":"error","error":"connection reset"}'
    exit 23 ;;
  *-unavailable)
    printf '%s\n' '{"type":"error","error":"unknown model"}'
    exit 23 ;;
  post-unknown)
    printf '%s\n' '{"type":"error","error":"synthetic unclassified terminal"}'
    exit 23 ;;
  post-explicit-fault-zero)
    printf '%s\n' '{"type":"error","error":"connection reset"}'
    exit 0 ;;
  post-unclassified-fault-zero)
    printf '%s\n' '{"type":"result","subtype":"error_unknown","is_error":true,"result":"synthetic unclassified terminal"}'
    exit 0 ;;
esac
printf '%s\n' '{"type":"result","subtype":"success","result":"synthetic fixture only","is_error":false,"usage":{"inputTokens":10,"outputTokens":4,"cacheReadTokens":3,"cacheWriteTokens":2}}'
`

type spikeLaunch struct {
	pid  int
	id   string
	done <-chan struct{}
}

type spikeTrial struct {
	t                                        *testing.T
	ctx                                      context.Context
	db                                       *store.Store
	home, repo, obj, before, receipt, binary string
	mu                                       sync.Mutex
	launches                                 []spikeLaunch
	scenario                                 string
	beforeLaunch                             func(string) error
}

func newSpikeTrial(t *testing.T, scenario string, health model.Health) *spikeTrial {
	t.Helper()
	binary := requireOfflineSpikeFixture(t)
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	t.Cleanup(cancel)
	testBin := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(testBin, 0700); err != nil {
		t.Fatal(err)
	}
	fakePath := filepath.Join(testBin, "cursor-agent")
	fake := fakeSpikeCursor
	if scenario == "executor-start-fails" {
		fake = "#!/not-a-possible-interpreter-cardex-test\n"
	}
	if err := os.WriteFile(fakePath, []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testBin, "case"), []byte(scenario), 0600); err != nil {
		t.Fatal(err)
	}
	// The fixture is the only possible Cursor in this test's search path.
	t.Setenv("PATH", testBin+":/usr/bin:/bin")
	if resolved, err := exec.LookPath("cursor-agent"); err != nil || resolved != fakePath {
		t.Fatalf("fake Cursor not first on PATH: %q %v", resolved, err)
	}
	t.Setenv("CARDEX_HOME", home)
	for _, item := range []struct {
		id     string
		health model.Health
	}{{"cursor", health}, {"fixture-alternate", model.HealthOK}} {
		channel := model.Channel{ID: item.id, Runner: model.RunnerCursor, SourceGroup: item.id, Family: "fixture-cursor", Tier: model.TierT2, Models: []string{spikeRequestedModel}, Concurrency: 1, Health: item.health}
		if err := db.CreateChannel(ctx, &channel); err != nil {
			t.Fatal(err)
		}
	}
	position := model.Positioning{ID: "fixture-position", Model: spikeRequestedModel, Family: "fixture-cursor", Tiers: []model.Tier{model.TierT2}}
	if err := db.CreatePositioning(ctx, &position); err != nil {
		t.Fatal(err)
	}
	f := &spikeTrial{t: t, ctx: ctx, db: db, home: home, repo: repo, obj: obj, before: rev(t, repo, "HEAD"), receipt: filepath.Join(testBin, "receipt"), binary: binary, scenario: scenario}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, l := range f.launches {
			if l.done == nil {
				continue
			}
			select {
			case <-l.done:
				continue
			default:
			}
			if pgid := executorPGID(f.home, l.id); pgid > 1 {
				_ = host.SignalGroup(pgid, syscall.SIGKILL)
			}
			_ = host.SignalProcess(l.pid, syscall.SIGKILL)
			select {
			case <-l.done:
			case <-time.After(time.Second):
			}
		}
	})
	return f
}

func (f *spikeTrial) cli(args ...string) {
	f.t.Helper()
	cmd := exec.CommandContext(f.ctx, f.binary, append([]string{"--home", f.home}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("cardex %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

func (f *spikeTrial) refuseRearm() {
	f.t.Helper()
	for _, verb := range []string{"retry", "revive", "resume"} {
		cmd := exec.CommandContext(f.ctx, f.binary, "--home", f.home, "card", verb, "spike")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "cannot be retried or revived") {
			f.t.Fatalf("card %s did not report one-shot refusal: %s %v", verb, out, err)
		}
	}
}

func (f *spikeTrial) add(duration string, accept bool) {
	f.t.Helper()
	acceptance := "test -s \"$CARDEX_CANDIDATE_DIR/evidence.txt\" && printf '%s\\n' " + spikeAcceptanceMarker
	if !accept {
		acceptance = "printf '%s\\n' " + spikeAcceptanceMarker + "; exit 31"
	}
	f.cli("card", "add", "--id", "spike", "--objective", f.obj, "--kind", "spike", "--tier", "T2",
		"--title", "offline spike", "--body", "Use isolated fixture evidence only",
		"--channel", "cursor", "--model", spikeRequestedModel,
		"--single-shot-duration", duration, "--acceptance", acceptance)
}

func (f *spikeTrial) runner(now time.Time) *Runner {
	r := New(f.home)
	r.Now = func() time.Time { return now }
	r.spawnNative = func(ctx context.Context, home, id, dir string) (int, <-chan struct{}, error) {
		var l spikeLaunch
		l.id = id
		var err error
		switch f.scenario {
		case "launcher-start-fails":
			err = errors.New("synthetic native launcher startup failure")
		case "launcher-no-host-receipt":
			exited := make(chan struct{})
			close(exited)
			l.done = exited
			l.pid = 41 // deliberately not a successful host; no process is started
		default:
			if f.beforeLaunch != nil {
				err = f.beforeLaunch(dir)
			}
			if err == nil {
				l.pid, l.done, err = f.startBuiltHost(home, id, dir)
			}
		}
		f.mu.Lock()
		f.launches = append(f.launches, l)
		f.mu.Unlock()
		return l.pid, l.done, err
	}
	return r
}

// The built entry point matters: on the protected path the host launches
// a private supervisor with os.Executable, which must resolve to cardex,
// not this Go test binary. Keep dispatch itself and its admission real.
func (f *spikeTrial) startBuiltHost(home, id, dir string) (int, <-chan struct{}, error) {
	cmd := exec.Command(f.binary, "host", id)
	cmd.Env = append(os.Environ(),
		"CARDEX_HOME="+home,
		"CARDEX_SCHED_HOST=1",
		"CARDEX_SCHED_ATTEMPT="+id,
	)
	proc.Detach(cmd)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return 0, nil, err
	}
	log, err := os.OpenFile(filepath.Join(dir, "launcher.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return 0, nil, err
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		log.Close()
		return 0, nil, err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); _ = log.Close(); close(done) }()
	return cmd.Process.Pid, done, nil
}

func (f *spikeTrial) tick(r *Runner) {
	f.t.Helper()
	if err := r.Tick(f.ctx); err != nil {
		f.t.Fatalf("scheduler tick: %v; attempts=%+v card=%+v", err, f.rows(), mustCard(f.t, f.db, "spike"))
	}
}

func (f *spikeTrial) rows() []model.Attempt {
	f.t.Helper()
	as, err := f.db.ListAttempts(f.ctx, "spike")
	if err != nil {
		f.t.Fatal(err)
	}
	return as
}

func (f *spikeTrial) waitUntil(label string, done func() bool) {
	f.t.Helper()
	limit := time.After(12 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !done() {
		select {
		case <-f.ctx.Done():
			f.t.Fatalf("context waiting for %s: %v", label, f.ctx.Err())
		case <-limit:
			f.t.Fatalf("waiting for %s: attempts=%+v, card=%+v, diagnostic=%s", label, f.rows(), mustCard(f.t, f.db, "spike"), f.diagnostic())
		case <-ticker.C:
		}
	}
}

func (f *spikeTrial) diagnostic() string {
	var d []string
	for _, a := range f.rows() {
		dir := roots.AttemptDir(f.home, a.ID, a.PromptPath)
		for _, n := range []string{"launcher.log", "output.log", "acceptance.log"} {
			if raw, err := os.ReadFile(filepath.Join(dir, n)); err == nil {
				d = append(d, n+"="+string(raw))
			}
		}
	}
	return strings.Join(d, " ")
}

func (f *spikeTrial) launchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.launches)
}

func (f *spikeTrial) spawns() []string {
	b, err := os.ReadFile(f.receipt)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (f *spikeTrial) doneHost() spikeLaunch {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.launches) != 1 || f.launches[0].done == nil {
		f.t.Fatalf("need exactly one real host: %+v", f.launches)
	}
	return f.launches[0]
}

func (f *spikeTrial) awaitHostExit(l spikeLaunch) {
	f.t.Helper()
	select {
	case <-l.done:
	case <-time.After(12 * time.Second):
		f.t.Fatalf("host %s still alive: %s", l.id, f.diagnostic())
	case <-f.ctx.Done():
		f.t.Fatal(f.ctx.Err())
	}
}

func (f *spikeTrial) restartTicks(now time.Time) {
	f.t.Helper()
	// New scheduler structs and Tick open separate DB connections exactly as
	// after restart. Advancing the scheduler clock crosses legacy backoffs.
	f.tick(f.runner(now.Add(12 * time.Hour)))
	f.tick(f.runner(now.Add(48 * time.Hour)))
}

func (f *spikeTrial) audit(wantRows, wantLaunches, wantSpawns int, success bool) model.Attempt {
	f.t.Helper()
	as, spawns := f.rows(), f.spawns()
	card := mustCard(f.t, f.db, "spike")
	if success {
		if card.Status != model.CardDone {
			f.t.Fatalf("success card=%s reason=%q diagnostic=%s", card.Status, card.WaitReason, f.diagnostic())
		}
	} else {
		switch card.Status {
		case model.CardNeedsInput, model.CardFailed, model.CardCanceled, model.CardPaused:
		default:
			f.t.Fatalf("attempt not terminal or blocked: card=%s reason=%q diagnostic=%s", card.Status, card.WaitReason, f.diagnostic())
		}
	}
	if len(as) != wantRows || f.launchCount() != wantLaunches || len(spawns) != wantSpawns {
		f.t.Fatalf("card=%s attempt rows=%d (want %d), host launches=%d (want %d), actual fake Cursor spawns=%d (want %d)",
			card.Status, len(as), wantRows, f.launchCount(), wantLaunches, len(spawns), wantSpawns)
	}
	cards, err := f.db.ListCards(f.ctx, f.obj)
	if err != nil || len(cards) != 1 {
		f.t.Fatalf("unexpected derived cards: %+v %v", cards, err)
	}
	if rev(f.t, f.repo, "HEAD") != f.before {
		f.t.Fatal("spike changed the integration HEAD")
	}
	if len(as) == 0 {
		f.t.Logf("attempt=none host-launches=%d actual-fake-cursor-spawns=%d final=%s reason=%q", f.launchCount(), len(spawns), card.Status, card.WaitReason)
		return model.Attempt{}
	}
	a := as[0]
	if a.Index != 0 || a.Route.Channel != "cursor" || a.Route.Model != spikeRequestedModel {
		f.t.Fatalf("not launched as approved: %+v", a)
	}
	if !success && strings.TrimSpace(card.WaitReason) == "" {
		f.t.Fatalf("no auditable reason on terminal card: %+v", card)
	}
	if success && (a.Outcome != model.OutcomePassed || a.Exit == nil || *a.Exit != 0) {
		f.t.Fatalf("bad success proof: %+v", a)
	}
	if !success && a.Outcome == model.OutcomePassed {
		f.t.Fatalf("failed runner promoted: %+v", a)
	}
	exit := "missing"
	if a.Exit != nil {
		exit = strconv.Itoa(*a.Exit)
	}
	f.t.Logf("attempt=%s requested-route=%s/%s host-launches=%d actual-fake-cursor-spawns=%d exit=%s class=%s outcome=%s final=%s reason=%q",
		a.ID, a.Route.Channel, a.Route.Model, f.launchCount(), len(spawns), exit, a.ErrorClass, a.Outcome, card.Status, card.WaitReason)
	events, err := f.db.ListEvents(f.ctx, "attempt:"+a.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range events {
		switch e.Type {
		case "host_finish", "card_canceled", "host_lost", "single_shot_disposed":
			f.t.Logf("audit %s %s", e.Type, e.Data)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(roots.AttemptDir(f.home, a.ID, a.PromptPath), "acceptance.log")); err == nil {
		f.t.Logf("independent acceptance log: %q", strings.TrimSpace(string(raw)))
	}
	return a
}

func (f *spikeTrial) requireAcceptance(a model.Attempt, exit int) {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(roots.AttemptDir(f.home, a.ID, a.PromptPath), "acceptance.log"))
	if err != nil || !strings.Contains(string(raw), "\n"+spikeAcceptanceMarker+"\n") || !strings.Contains(string(raw), fmt.Sprintf(" exit=%d ", exit)) {
		f.t.Fatalf("independent acceptance did not actually run: %s %v", raw, err)
	}
}

func (f *spikeTrial) requireAnswerArtifact(a model.Attempt) {
	f.t.Helper()
	if raw, err := os.ReadFile(filepath.Join(a.Worktree, "evidence.txt")); err != nil || string(raw) != "adequate evidence\n" {
		f.t.Fatalf("missing diagnostic evidence: %s %v", raw, err)
	}
}

func (f *spikeTrial) duration(a model.Attempt) time.Duration {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(roots.AttemptDir(f.home, a.ID, a.PromptPath), "hard-duration"))
	if err != nil {
		f.t.Fatal(err)
	}
	d, err := time.ParseDuration(strings.TrimSpace(string(raw)))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Logf("attempt=%s sched hard-duration=%s", a.ID, d)
	return d
}

func TestSingleShotSpikeOfflineCLIAndFailedRunnerCannotPromote(t *testing.T) {
	cases := []struct {
		name                    string
		class                   model.ErrorClass
		exit                    int
		output, accept, success bool
	}{
		{"pre-timeout", model.ErrorTimeout, 23, false, true, false},
		{"pre-transport", model.ErrorTransport, 23, false, true, false},
		{"post-timeout", model.ErrorTimeout, 23, true, true, false},
		{"post-transport", model.ErrorTransport, 23, true, true, false},
		{"post-unavailable", model.ErrorUnavailable, 23, true, true, false},
		{"post-unknown", "", 23, true, true, false},
		{"post-explicit-fault-zero", model.ErrorTransport, 0, true, true, false},
		{"post-unclassified-fault-zero", "", 0, true, true, false},
		{"acceptance-fails", "", 0, true, false, false},
		{"invalid-result", "", 0, true, true, false},
		{"positive", "", 0, true, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newSpikeTrial(t, c.name, model.HealthOK)
			f.add("15m", c.accept)
			now := time.Now().UTC()
			f.tick(f.runner(now))
			f.awaitHostExit(f.doneHost())
			f.restartTicks(now)
			a := f.audit(1, 1, 1, c.success)
			if got := f.duration(a); got != 15*time.Minute {
				t.Fatalf("stored duration %s, want 15m", got)
			}
			if a.Exit == nil || *a.Exit != c.exit || a.ErrorClass != c.class {
				t.Fatalf("wanted exit=%d class=%q, got %+v", c.exit, c.class, a)
			}
			if c.output {
				f.requireAnswerArtifact(a)
			}
			if c.output {
				acceptExit := 0
				if !c.accept {
					acceptExit = 31
				}
				f.requireAcceptance(a, acceptExit)
			}
			if c.name == "post-unknown" {
				f.refuseRearm()
				f.restartTicks(now)
				f.audit(1, 1, 1, false)
			}
			if c.name == "invalid-result" && a.Outcome != model.OutcomeResultUnparsable {
				t.Fatalf("malformed result was not recorded: %+v", a)
			}
			if c.success {
				f.requireUsageReceipt(a)
			}
			if c.class == model.ErrorTimeout && attemptHasHostStop(f, a, "deadline") {
				t.Fatal("the fake CLI diagnostic was mistaken for a real host timer")
			}
		})
	}
}

func (f *spikeTrial) requireUsageReceipt(a model.Attempt) {
	f.t.Helper()
	events, err := f.db.ListEvents(f.ctx, "attempt:"+a.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range events {
		if e.Type != "host_finish" {
			continue
		}
		var receipt struct {
			Usage struct {
				Total     *int64 `json:"total"`
				CacheRead *int64 `json:"cache_read"`
				Terminal  bool   `json:"terminal"`
			} `json:"usage_receipt"`
		}
		if err := json.Unmarshal(e.Data, &receipt); err != nil {
			f.t.Fatal(err)
		}
		if receipt.Usage.Total == nil || *receipt.Usage.Total != 19 || receipt.Usage.CacheRead == nil || *receipt.Usage.CacheRead != 3 || !receipt.Usage.Terminal || a.Usage.Tokens != 19 {
			f.t.Fatalf("legacy usage total not kept alongside cache read: %+v; host receipt=%s", a.Usage, e.Data)
		}
		return
	}
	f.t.Fatal("missing host usage receipt")
}

func attemptHasHostStop(f *spikeTrial, a model.Attempt, stop string) bool {
	f.t.Helper()
	es, err := f.db.ListEvents(f.ctx, "attempt:"+a.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range es {
		if e.Type == "host_finish" {
			var receipt struct {
				Stop string `json:"stop"`
			}
			if err := json.Unmarshal(e.Data, &receipt); err != nil {
				f.t.Fatal(err)
			}
			if receipt.Stop == stop || (stop == "deadline" && receipt.Stop == "hard_limit_timeout") {
				return true
			}
		}
	}
	return false
}

func readSpikePIDReceipt(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		t.Fatal("empty PID receipt")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 1 {
		t.Fatalf("bad PID receipt: %s", raw)
	}
	return pid
}

func liveSpikeProcess(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	remaining := strings.TrimSpace(string(data)[strings.LastIndexByte(string(data), ')')+1:])
	return !strings.HasPrefix(remaining, "Z ") && !strings.HasPrefix(remaining, "X ")
}

func waitSpikeChild(f *spikeTrial) (int, int) {
	f.t.Helper()
	f.waitUntil("executor and child spawn", func() bool {
		if len(f.spawns()) != 1 {
			return false
		}
		b, e := os.ReadFile(f.receipt + ".child")
		return e == nil && strings.TrimSpace(string(b)) != ""
	})
	return readSpikePIDReceipt(f.t, f.receipt), readSpikePIDReceipt(f.t, f.receipt+".child")
}

func TestSingleShotSpikeOfflineRealDeadlineAndCancellation(t *testing.T) {
	for _, scenario := range []string{"deadline", "canceled", "lost-host"} {
		t.Run(scenario, func(t *testing.T) {
			f := newSpikeTrial(t, scenario, model.HealthOK)
			limit := "15m"
			if scenario == "deadline" {
				limit = "900ms"
			}
			f.add(limit, true)
			now := time.Now().UTC()
			f.tick(f.runner(now))
			l := f.doneHost()
			pid, child := waitSpikeChild(f)
			var ownerKilledAt time.Time
			switch scenario {
			case "canceled":
				f.cli("card", "cancel", "spike")
			case "lost-host":
				if !liveSpikeProcess(pid) || !liveSpikeProcess(child) {
					t.Fatal("launcher loss must be injected while executor and child are alive")
				}
				ownerKilledAt = time.Now()
				// Kill only the host, not the executor or its group. Do not
				// run another scheduler tick until containment has finished.
				if err := host.SignalProcess(l.pid, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				f.awaitHostExit(l)
			}
			f.waitUntil("executor and child are no longer running", func() bool { return !liveSpikeProcess(pid) && !liveSpikeProcess(child) })
			stopped := time.Now()
			f.awaitHostExit(l)
			if !ownerKilledAt.IsZero() {
				elapsed := stopped.Sub(ownerKilledAt)
				t.Logf("elapsed-from-host-SIGKILL-to-autonomous-executor+child-stop=%s executor=%d child=%d (no scheduler running)", elapsed, pid, child)
				if elapsed > 4*time.Second {
					t.Fatalf("lost host did not stop its group promptly: %s", elapsed)
				}
				if len(f.rows()) != 1 || f.launchCount() != 1 || len(f.spawns()) != 1 {
					t.Fatal("unexpected launch while scheduler was absent")
				}
			}
			f.restartTicks(now)
			a := f.audit(1, 1, 1, false)
			gotDuration := f.duration(a)
			wantDuration, _ := time.ParseDuration(limit)
			if gotDuration != wantDuration {
				t.Fatalf("duration=%s, want %s", gotDuration, wantDuration)
			}
			if scenario == "deadline" {
				parts := strings.Fields(f.spawns()[0])
				nanos, err := strconv.ParseInt(parts[1], 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				elapsed := stopped.Sub(time.Unix(0, nanos))
				t.Logf("configured=%s elapsed-from-fake-Cursor-entry-to-executor+child-stop=%s executor=%d child=%d", gotDuration, elapsed, pid, child)
				if elapsed < 500*time.Millisecond || elapsed > 2500*time.Millisecond || a.ErrorClass != model.ErrorTimeout || !attemptHasHostStop(f, a, "deadline") {
					t.Fatalf("not real deadline: elapsed=%s attempt=%+v diagnostic=%s", elapsed, a, f.diagnostic())
				}
			} else if attemptHasHostStop(f, a, "deadline") || a.ErrorClass == model.ErrorTimeout {
				t.Fatalf("%s became host timeout: %+v", scenario, a)
			}
			if scenario == "lost-host" && a.Exit != nil {
				t.Fatalf("lost host fabricated executor exit: %+v", a)
			}
			if scenario == "canceled" && (mustCard(t, f.db, "spike").Status != model.CardCanceled || !attemptHasHostStop(f, a, "canceled")) {
				t.Fatal("canceled card or host cancellation receipt missing")
			}
		})
	}
}

func TestSingleShotSpikeOfflineRouteAndStartupFailure(t *testing.T) {
	for _, scenario := range []string{"unavailable-route", "launcher-start-fails", "launcher-no-host-receipt", "executor-start-fails", "duration-absent", "duration-mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			health := model.HealthOK
			if scenario == "unavailable-route" {
				health = model.HealthAuthFailed
			}
			f := newSpikeTrial(t, scenario, health)
			switch scenario {
			case "duration-absent":
				f.beforeLaunch = func(dir string) error { return os.Remove(filepath.Join(dir, "hard-duration")) }
			case "duration-mismatch":
				f.beforeLaunch = func(dir string) error { return os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("1h"), 0600) }
			}
			f.add("15m", true)
			now := time.Now().UTC()
			f.tick(f.runner(now))
			if scenario == "executor-start-fails" || strings.HasPrefix(scenario, "duration-") {
				f.awaitHostExit(f.doneHost())
			}
			f.restartTicks(now)
			if scenario == "unavailable-route" {
				f.refuseRearm()
				f.audit(0, 0, 0, false)
			} else {
				f.audit(1, 1, 0, false)
			}
		})
	}
}

func TestSingleShotSpikeOfflineLegacyControl(t *testing.T) {
	f := newSpikeTrial(t, "legacy-post", model.HealthOK)
	// card add records the operator pin. Without it, spike routing requires an
	// exec capability on the positioning row and never starts a host.
	c := model.Card{ID: "spike", Objective: f.obj, Kind: model.KindSpike, Status: model.CardReady, Tier: model.TierT2,
		Title: "legacy spike", Body: "isolated control", Channel: "cursor", Model: spikeRequestedModel,
		ManualChannel: "cursor", ManualModel: spikeRequestedModel, Acceptance: []string{"test -s evidence.txt"}}
	if err := f.db.CreateCard(f.ctx, &c); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	f.tick(f.runner(now))
	f.awaitHostExit(f.doneHost())
	// Harvest the finished attempt before the legacy transport backoff elapses.
	// Current spike harvest records a non-zero runner exit as transport; it does
	// not salvage the retained artifact into a pass.
	f.tick(f.runner(now))
	as := f.rows()
	if len(as) != 1 || f.launchCount() != 1 || len(f.spawns()) != 1 {
		t.Fatalf("legacy rows=%+v launches=%d spawns=%v", as, f.launchCount(), f.spawns())
	}
	a := as[0]
	card := mustCard(t, f.db, "spike")
	if a.Exit == nil || *a.Exit != 23 || a.ErrorClass != model.ErrorTransport || a.Outcome != model.OutcomeTransport || card.Status == model.CardDone || strings.Contains(card.WaitReason, "single-shot") {
		t.Fatalf("legacy transport failure changed: attempt=%+v status=%s reason=%q", a, card.Status, card.WaitReason)
	}
	if f.duration(a) != time.Hour {
		t.Fatal("legacy duration default changed")
	}
	// A legacy spike may retry after the transport backoff. The single-shot
	// fence is what must stay off this card.
	f.tick(f.runner(now.Add(12 * time.Hour)))
	if f.launchCount() != 2 || len(f.rows()) != 2 || len(f.spawns()) != 2 {
		t.Fatalf("legacy retry missing: rows=%+v launches=%d spawns=%v card=%+v", f.rows(), f.launchCount(), f.spawns(), mustCard(t, f.db, "spike"))
	}
	f.mu.Lock()
	retry := f.launches[1]
	f.mu.Unlock()
	f.awaitHostExit(retry)
	f.tick(f.runner(now.Add(12 * time.Hour)))
	var retried model.Attempt
	for _, row := range f.rows() {
		if row.Index == 1 {
			retried = row
		}
	}
	if retried.ID == "" || retried.EndedAt.IsZero() || retried.Outcome != model.OutcomeTransport {
		t.Fatalf("legacy retry did not finish: %+v", f.rows())
	}
	t.Logf("legacy-control attempt=%s exit=23 class=%s outcome=%s retry=%s retry-outcome=%s duration=1h", a.ID, a.ErrorClass, a.Outcome, retried.ID, retried.Outcome)
}

// Two schedulers can race while a durable attempt exists but the OS launch
// has not issued a receipt. There must still be only one spawn.
func TestSingleShotSpikeOfflineConcurrentScheduler(t *testing.T) {
	f := newSpikeTrial(t, "positive", model.HealthOK)
	f.add("15m", true)
	entered, release := make(chan struct{}), make(chan struct{})
	var enter, completion sync.Once
	unblock := func() { completion.Do(func() { close(release) }) }
	defer unblock()
	f.beforeLaunch = func(string) error {
		winner := false
		enter.Do(func() { winner = true; close(entered) })
		if winner {
			select {
			case <-release:
			case <-f.ctx.Done():
				return f.ctx.Err()
			}
		}
		return nil
	}
	now := time.Now().UTC()
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { errs <- f.runner(now).Tick(f.ctx) }()
	}
	finished := false
	select {
	case <-entered:
	case err := <-errs:
		if err != nil {
			t.Fatal(err)
		}
		finished = true
		f.waitUntil("first scheduler reaches native start", func() bool {
			select {
			case <-entered:
				return true
			default:
				return false
			}
		})
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	// Whichever scheduler did not reserve must finish while the sole winner is delayed.
	if !finished {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent scheduler blocked behind outside-the-transaction executor start")
		}
	}
	unblock()
	select {
	case err := <-errs:
		if err != nil {
			t.Fatal(err)
		}
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	f.awaitHostExit(f.doneHost())
	f.restartTicks(now)
	f.requireAcceptance(f.audit(1, 1, 1, true), 0)
}

// A crash or a stale invocation can bring back a second host for the same
// ID. The process receipt demonstrates that the executor itself never restarts.
func TestSingleShotSpikeOfflineDirectDuplicateHostIsDenied(t *testing.T) {
	f := newSpikeTrial(t, "deadline", model.HealthOK)
	f.add("3s", true)
	now := time.Now().UTC()
	f.tick(f.runner(now))
	l := f.doneHost()
	_, _ = waitSpikeChild(f)
	a := f.rows()[0]
	dir := roots.AttemptDir(f.home, a.ID, a.PromptPath)
	duplicatePID, duplicateDone, err := f.startBuiltHost(f.home, a.ID, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-duplicateDone:
		default:
			_ = host.SignalProcess(duplicatePID, syscall.SIGKILL)
		}
	})
	f.awaitHostExit(spikeLaunch{id: a.ID, pid: duplicatePID, done: duplicateDone})
	if n := len(f.spawns()); n != 1 {
		t.Fatalf("duplicate host caused %d executor spawns", n)
	}
	f.awaitHostExit(l)
	f.restartTicks(now)
	f.audit(1, 1, 1, false)
}
