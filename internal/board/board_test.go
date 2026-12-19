package board

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestSubscriptionHTMLAndJSON(t *testing.T) {
	db, home := seedCurrent(t)
	before := snapshot(t, db)
	now := time.Now().UTC().Truncate(time.Second)
	raw := `[{"provider":"codex","source":"codex-cli","account":"secret-sentinel","usage":{"identity":{"accountEmail":"secret-sentinel"},"updatedAt":"` + now.Format(time.RFC3339) + `","primary":{"usedPercent":100,"title":"5 hours","resetsAt":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}}}]`
	s, err := quota.ParseCodexBar(strings.NewReader(raw), "codex", now)
	must(t, err)
	zeroCredits := 0.0
	s.Credits, s.CreditsAt = &zeroCredits, now
	must(t, quota.SaveSubscription(home, "", "ch-main", s))
	for _, path := range []string{"/channels?tab=quota", "/api/channels?tab=quota"} {
		rr := do(t, http.MethodGet, path)
		body := rr.Body.String()
		if rr.Code != http.StatusOK || strings.Contains(body, "secret-sentinel") || !strings.Contains(body, "codex-cli") {
			t.Fatalf("%s %d %s", path, rr.Code, body)
		}
	}
	body := do(t, http.MethodGet, "/channels?tab=quota").Body.String()
	for _, want := range []string{"订阅剩余 0%", "有效快照", "映射确认：unconfirmed", "unknown（未接入）", "15 分钟内有效", "不是供应商余额", `time data-measured datetime="` + now.Format(time.RFC3339)} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Count(body, "time data-measured ") != 2 || !strings.Contains(body, "0 credits") {
		t.Fatal("measurement timestamps need localization without a reset countdown; zero credits must remain visible")
	}
	s.CapturedAt = now.Add(-quota.SubscriptionMaxAge - time.Second)
	must(t, quota.SaveSubscription(home, "", "ch-main", s))
	body = do(t, http.MethodGet, "/channels?tab=quota").Body.String()
	if !strings.Contains(body, "unknown（快照过期）") || strings.Contains(body, "订阅剩余 0%") || !strings.Contains(body, "0 credits") {
		t.Fatal("stale subscription remained visible as known")
	}
	files, err := filepath.Glob(filepath.Join(home, "subscription-usage", "*.json"))
	must(t, err)
	must(t, os.WriteFile(files[0], []byte("secret-sentinel"), 0o600))
	body = do(t, http.MethodGet, "/channels?tab=quota").Body.String()
	if !strings.Contains(body, "unknown（快照不可读）") || strings.Contains(body, "secret-sentinel") {
		t.Fatal("malformed snapshot failed open or leaked content")
	}
	if !reflect.DeepEqual(before, snapshot(t, db)) {
		t.Fatal("read-only board modified database")
	}
}

func TestPlainChannelMatchesPreSubscriptionMappingBoard(t *testing.T) {
	db, _ := openHome(t)
	must(t, db.CreateChannel(t.Context(), &model.Channel{
		ID: "plain-channel", Runner: model.RunnerFake, Tier: model.TierT1, Models: []string{"plain-model"}, Health: model.HealthOK,
	}))
	const wantHTML = `<article class="panel channel">
<div class="ch-head" id="channel-plain-channel"><div class="grow"><div class="title">plain-channel</div><div class="meta"><span>fake</span><span>订阅组 unknown（未标记）</span></div></div><span class="pill t-ok">正常</span></div>
<div class="meta"><span class="chip">plain-model</span></div>
<div class="kv" style="margin-top:16px"><span>占用 / 本地并发</span><b>0 / 不设上限</b><span>渠道配置等级</span><b>T1</b><span>本地额度保留比例</span><b>0%</b></div>

<div class="subscription"><span>供应商订阅余量</span><b>unknown（未接入）</b></div>

<p class="quota-caption">以下为 CardeX 本地窗口快照，不是供应商余额。</p>
<span class="k">health ok redline 0 occupied 0 concurrency 0</span>
<div class="empty">本地额度 unknown · 没有窗口记录。</div>
</article>`
	html := do(t, http.MethodGet, "/channels?tab=quota")
	_, article, found := strings.Cut(html.Body.String(), `<article class="panel channel">`)
	article, _, closed := strings.Cut(article, "</article>")
	if got := `<article class="panel channel">` + article + "</article>"; html.Code != http.StatusOK || !found || !closed || got != wantHTML {
		t.Errorf("plain channel HTML changed (HTTP %d):\n%s", html.Code, got)
	}
	api := do(t, http.MethodGet, "/api/channels?tab=quota")
	var payload struct {
		Channels []json.RawMessage `json:"channels"`
	}
	must(t, json.Unmarshal(api.Body.Bytes(), &payload))
	const wantJSON = `{"id":"plain-channel","runner":"fake","source_group":"","tier":"T1","models":["plain-model"],"health":"ok","redline":0,"concurrency":0,"occupied":0,"windows":[]}`
	if api.Code != http.StatusOK || len(payload.Channels) != 1 || string(payload.Channels[0]) != wantJSON {
		t.Errorf("plain channel JSON changed (HTTP %d): %s", api.Code, api.Body)
	}
}

func TestSubscriptionMappingAndHoldOnBoard(t *testing.T) {
	db, home := seedCurrent(t)
	ch, err := db.GetChannel(t.Context(), "ch-main")
	must(t, err)
	ch.Redline = .1
	must(t, db.UpdateChannel(t.Context(), &ch))
	now := time.Now().UTC().Truncate(time.Second)
	confirm, err := quota.SaveMappingConfirmation(home, ch, "codex", now)
	must(t, err)
	reset := now.Add(time.Hour)
	must(t, quota.SaveRedlineHold(home, quota.RedlineHold{Key: confirm.Key, Provider: confirm.Provider,
		Fingerprint: confirm.Fingerprint, Floor: .05, Redline: .1, ResetAt: reset}))
	assertContains(t, do(t, http.MethodGet, "/channels?tab=quota").Body.String(), "映射确认：confirmed", "held until", reset.Format(time.RFC3339))
	assertContains(t, do(t, http.MethodGet, "/api/channels?tab=quota").Body.String(), `"subscription_mapping":"confirmed"`, `"subscription_held_until":"`+reset.Format(time.RFC3339)+`"`)
}

func TestSubscriptionGrokExhaustionOnBoard(t *testing.T) {
	db, home := seedCurrent(t)
	ch, err := db.GetChannel(t.Context(), "ch-main")
	must(t, err)
	ch.Runner = model.RunnerGrok
	must(t, db.UpdateChannel(t.Context(), &ch))
	must(t, quota.SaveGrokExhaustion(home, ch, time.Now()))
	assertContains(t, do(t, http.MethodGet, "/channels?tab=quota").Body.String(), "Grok Build 余额耗尽（402）")
	assertContains(t, do(t, http.MethodGet, "/api/channels?tab=quota").Body.String(), `"subscription_hold_reason":"grok_build_balance_exhausted"`)
}

func TestModelActivityGroupsActualRoutes(t *testing.T) {
	channels := []model.Channel{
		{ID: "sub-b", Models: []string{"grok-code", "gpt-review"}},
		{ID: "sub-a", Models: []string{"grok-code", "grok-code"}},
	}
	lanes := []runningLane{
		{Attempt: "a1", Card: "c1", Model: "grok-code", Channel: "sub-a"},
		{Attempt: "a2", Card: "c2", Model: "grok-code", Channel: "sub-a"},
		{Attempt: "a3", Card: "c3", Model: "grok-code", Channel: "sub-b"},
		{Attempt: "a4", Card: "c4", Model: "retired-model", Channel: "removed-channel"},
		{Attempt: "a5", Card: "c5"},
	}
	got := buildModelActivity(channels, lanes)
	if len(got) != 4 || got[0].Name != "grok-code" || len(got[0].Tasks) != 3 || !reflect.DeepEqual(got[0].Channels, []string{"sub-a", "sub-b"}) {
		t.Fatalf("grouping: %#v", got)
	}
	byName := map[string]modelActivity{}
	for _, m := range got {
		byName[m.Name] = m
	}
	if len(byName["gpt-review"].Tasks) != 0 || len(byName["retired-model"].Tasks) != 1 || len(byName["未知模型"].Tasks) != 1 {
		t.Fatalf("idle, removed or unknown model lost: %#v", got)
	}
	if len(buildModelActivity(nil, nil)) != 0 {
		t.Fatal("empty activity")
	}
}

func TestLocalQuotaDoesNotGuess(t *testing.T) {
	now := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	valid := model.QuotaWindow{LimitTokens: 100, Remaining: .42, Confidence: 1, ResetAt: now.Add(time.Hour)}
	cases := []struct {
		name   string
		change func(*model.QuotaWindow)
		want   string
	}{
		{"snapshot", func(*model.QuotaWindow) {}, "42%"},
		{"exhausted", func(w *model.QuotaWindow) { w.Remaining = 0 }, "0%"},
		{"no-limit", func(w *model.QuotaWindow) { w.LimitTokens = 0 }, "unknown（未知）"},
		{"request-limit", func(w *model.QuotaWindow) { w.LimitTokens = 0; w.LimitRequests = 20 }, "42%"},
		{"no-confidence", func(w *model.QuotaWindow) { w.Confidence = 0 }, "unknown（未知）"},
		{"expired", func(w *model.QuotaWindow) { w.ResetAt = now }, "unknown（未知）"},
		{"negative", func(w *model.QuotaWindow) { w.Remaining = -.1 }, "unknown（未知）"},
		{"over-full", func(w *model.QuotaWindow) { w.Remaining = 1.1 }, "unknown（未知）"},
		{"nan", func(w *model.QuotaWindow) { w.Remaining = math.NaN() }, "unknown（未知）"},
		{"infinite", func(w *model.QuotaWindow) { w.Remaining = math.Inf(1) }, "unknown（未知）"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := valid
			tc.change(&w)
			v := windowView{CurrentRemaining: localWindowRemaining(w, now)}
			if got := v.PercentLabel(); got != tc.want {
				t.Fatalf("%s want %s", got, tc.want)
			}
		})
	}
}

func TestModelAndQuotaViews(t *testing.T) {
	db, _ := seedCurrent(t)
	ctx := context.Background()
	ch, err := db.GetChannel(ctx, "ch-main")
	must(t, err)
	ch.Models = []string{"grok-code", "gpt-review"}
	ch.SourceGroup = "shared-subscription"
	ch.Concurrency = 0
	must(t, db.UpdateChannel(ctx, &ch))
	a, err := db.GetAttempt(ctx, "a-run")
	must(t, err)
	a.Route.Model = "grok-code"
	must(t, db.UpdateAttempt(ctx, &a))
	before := snapshot(t, db)
	models := do(t, http.MethodGet, "/channels")
	assertContains(t, models.Body.String(), "模型与额度", "模型运行", "grok-code", "gpt-review", "路并行", "c-run", "渠道与额度")
	if strings.Contains(models.Body.String(), "本地窗口快照") {
		t.Fatal("quota details leaked into model tab")
	}
	quota := do(t, http.MethodGet, "/channels?tab=quota")
	assertContains(t, quota.Body.String(), "shared-subscription", "不设上限", "unknown（未接入）", "本地窗口快照", "当前数据库使用新编号：T1 最强", "T3 较轻量")
	assertContains(t, quota.Body.String(), ".channel .ch-head[id]{scroll-margin-top:96px}", ".channel .ch-head[id]{scroll-margin-top:160px}")
	if strings.Contains(quota.Body.String(), "class=\"model-activity\"") {
		t.Fatal("model details leaked into quota tab")
	}
	view := decode[channelsView](t, do(t, http.MethodGet, "/api/channels"))
	if view.Running != 1 || view.ActiveModels != 1 || view.ActiveChannels != 1 {
		t.Fatalf("counts: %#v", view)
	}
	assertContains(t, do(t, http.MethodGet, "/").Body.String(), "正在使用的模型", "grok-code", "1 路")
	if !reflect.DeepEqual(before, snapshot(t, db)) {
		t.Fatal("resource views changed stored data")
	}
}

func TestModelViewsEmpty(t *testing.T) {
	_, _ = openHome(t)
	assertContains(t, do(t, http.MethodGet, "/channels").Body.String(), "还没有模型")
	assertContains(t, do(t, http.MethodGet, "/channels?tab=quota").Body.String(), "还没有配置渠道", "unknown")
	view := decode[channelsView](t, do(t, http.MethodGet, "/api/channels"))
	if view.ActiveModels != 0 || view.Running != 0 || len(view.Models) != 0 {
		t.Fatalf("empty counts: %#v", view)
	}
}

func TestViewsHTMLAndJSON(t *testing.T) {
	t.Chdir(t.TempDir())
	db, home := seedCurrent(t)
	before := snapshot(t, db)
	mainChannel, err := db.GetChannel(context.Background(), "ch-main")
	must(t, err)
	reset5h := mainChannel.QuotaWindows[0].ResetAt.Format(time.RFC3339)
	resetWeekly := mainChannel.QuotaWindows[1].ResetAt.Format(time.RFC3339)

	paths := []string{
		"/", "/api/work",
		"/channels", "/api/channels",
		"/cards/c-run", "/api/cards/c-run",
		"/history", "/api/history",
		"/attempts/a-end/output.log",
		"/missing",
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, path := range paths {
			rec := do(t, method, path)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s: status %d, want 405", method, path, rec.Code)
			}
		}
	}

	htmlCurrent := do(t, http.MethodGet, "/")
	jsonCurrent := do(t, http.MethodGet, "/api/work")
	if htmlCurrent.Code != http.StatusOK || jsonCurrent.Code != http.StatusOK {
		t.Fatalf("current status html=%d json=%d", htmlCurrent.Code, jsonCurrent.Code)
	}
	if ct := htmlCurrent.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("html content-type %q", ct)
	}
	if ct := jsonCurrent.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("json content-type %q", ct)
	}
	body := htmlCurrent.Body.String()
	assertContains(t, body, "objective o-live", "node n-mod status frozen open_questions 2",
		"node n-dir status drafting open_questions 0", "status waiting count 1", "status paused count 0",
		"waiting c-wait reason blocked by c-merge on calc.go Answer",
		"attempt a-run", "claim calc.go Answer", "merge c-merge", "question q-open", "freeze the direction?")
	if strings.Contains(body, "<script>alert") {
		t.Fatal("objective title script was not escaped")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatal("escaped script marker missing")
	}
	if strings.Contains(body, "<script src") || strings.Contains(body, "https://") || strings.Contains(body, "http://") {
		t.Fatal("page loads a third-party script URL")
	}
	assertPollerReloads(t, body)
	for _, hidden := range []string{"o-paused", "c-on-paused", "c-paused", "c-held", "c-v1", "o-done", "o-canceled", "o-cand", "q-done", "q-hist", "a-end"} {
		if strings.Contains(body, hidden) {
			t.Fatalf("default html contains %s", hidden)
		}
	}

	current := decode[currentView](t, jsonCurrent)
	if len(current.Objectives) != 1 || current.Objectives[0].ID != "o-live" {
		t.Fatalf("objectives %#v", current.Objectives)
	}
	if current.Objectives[0].Title != "xss <script>alert(1)</script>" {
		t.Fatalf("title %#v", current.Objectives[0].Title)
	}
	if got := nodeByID(current.Objectives[0].Nodes, "n-mod").OpenQuestionCount; got != 2 {
		t.Fatalf("open questions %d", got)
	}
	if got := countOf(current.StatusCounts, "waiting"); got != 1 {
		t.Fatalf("waiting count %d", got)
	}
	if got := countOf(current.StatusCounts, "paused"); got != 0 {
		t.Fatalf("paused count %d", got)
	}
	if got := countOf(current.StatusCounts, "merge_queued"); got != 1 {
		t.Fatalf("merge count %d", got)
	}
	if len(current.Waiting) != 1 || current.Waiting[0].ID != "c-wait" || current.Waiting[0].WaitReason != "blocked by c-merge on calc.go Answer" {
		t.Fatalf("waiting %#v", current.Waiting)
	}
	if len(current.RunningAttempts) != 1 || current.RunningAttempts[0].ID != "a-run" {
		t.Fatalf("running %#v", current.RunningAttempts)
	}
	if len(current.RunningAttempts[0].Claims) != 1 || current.RunningAttempts[0].Claims[0].Path != "calc.go" || current.RunningAttempts[0].Claims[0].Symbol != "Answer" {
		t.Fatalf("claims %#v", current.RunningAttempts[0].Claims)
	}
	if len(current.MergeQueue) != 1 || current.MergeQueue[0].ID != "c-merge" {
		t.Fatalf("merge %#v", current.MergeQueue)
	}
	if len(current.PendingQuestions) != 1 || current.PendingQuestions[0].ID != "q-open" {
		t.Fatalf("questions %#v", current.PendingQuestions)
	}
	raw := jsonCurrent.Body.String()
	for _, hidden := range []string{"o-paused", "c-on-paused", "c-paused", "c-held", "c-v1", "o-done", "q-done", "a-end"} {
		if strings.Contains(raw, hidden) {
			t.Fatalf("default json contains %s", hidden)
		}
	}

	htmlCh := do(t, http.MethodGet, "/channels?tab=quota")
	jsonCh := do(t, http.MethodGet, "/api/channels")
	chBody := htmlCh.Body.String()
	assertContains(t, chBody, "health degraded", "redline 0.25", "occupied 1 concurrency 4",
		"window 5h remaining 0.5 confidence 1 reset "+reset5h,
		"window weekly remaining 0.25 confidence 0.5 reset "+resetWeekly,
		"occupied 0 concurrency 2")
	assertPollerReloads(t, chBody)
	channels := decode[channelsView](t, jsonCh)
	main := channelByID(channels.Channels, "ch-main")
	if main.Health != "degraded" || main.Redline != 0.25 || main.Occupied != 1 || main.Concurrency != 4 {
		t.Fatalf("channel %#v", main)
	}
	if len(main.Windows) != 2 || main.Windows[0].Name != "5h" || main.Windows[0].Remaining == nil || *main.Windows[0].Remaining != 0.5 || main.Windows[0].Confidence != 1 || main.Windows[0].ResetAt != reset5h {
		t.Fatalf("windows %#v", main.Windows)
	}
	if current := main.Windows[0].CurrentRemaining; current == nil || *current != 0.5 {
		t.Fatalf("unexpired window has no current remaining quota: %+v", main.Windows[0])
	}
	idle := channelByID(channels.Channels, "ch-idle")
	if idle.Occupied != 0 || idle.Concurrency != 2 || idle.Health != "ok" {
		t.Fatalf("idle %#v", idle)
	}

	htmlCard := do(t, http.MethodGet, "/cards/c-run")
	jsonCard := do(t, http.MethodGet, "/api/cards/c-run")
	cardBody := htmlCard.Body.String()
	assertContains(t, cardBody, "attempt a-run", "attempt a-end", "filtered-because-redline", "tests_failed", "boom-excerpt", `href="/attempts/a-end/output.log"`)
	card := decode[cardView](t, jsonCard)
	if card.ID != "c-run" || len(card.Attempts) != 2 {
		t.Fatalf("card %#v", card)
	}
	ended := attemptByID(card.Attempts, "a-end")
	if ended.Outcome != "tests_failed" || ended.ErrorExcerpt != "boom-excerpt" || !ended.Ended {
		t.Fatalf("ended %#v", ended)
	}
	if len(ended.RouteReason.Filtered) != 1 || ended.RouteReason.Filtered[0].Reason != "filtered-because-redline" {
		t.Fatalf("route %#v", ended.RouteReason)
	}
	if ended.LogTailURL != "/attempts/a-end/output.log" {
		t.Fatalf("log url %s", ended.LogTailURL)
	}
	logRec := do(t, http.MethodGet, ended.LogTailURL)
	if logRec.Code != http.StatusOK {
		t.Fatalf("log status %d", logRec.Code)
	}
	logBody := logRec.Body.String()
	if !strings.Contains(logBody, "MARKER_END_PRESENT") || strings.Contains(logBody, "MARKER_EARLY_NOT_IN_TAIL") {
		t.Fatalf("log tail missing end or containing early marker, len=%d", len(logBody))
	}
	assertPollerReloads(t, cardBody)

	htmlHist := do(t, http.MethodGet, "/history")
	jsonHist := do(t, http.MethodGet, "/api/history")
	histBody := htmlHist.Body.String()
	assertContains(t, histBody, "history objective o-done", "history objective o-canceled", "history card c-v1", "history card c-held")
	assertPollerReloads(t, histBody)
	for _, hidden := range []string{"c-run", "o-live", "o-cand", "c-ready"} {
		if strings.Contains(histBody, hidden) {
			t.Fatalf("history html contains %s", hidden)
		}
	}
	hist := decode[historyView](t, jsonHist)
	ids := itemIDs(hist.Items)
	for _, id := range []string{"o-done", "o-canceled", "c-v1", "c-held"} {
		if !ids[id] {
			t.Fatalf("history missing %s in %#v", id, hist.Items)
		}
	}
	for _, id := range []string{"o-live", "o-cand", "c-run", "c-ready"} {
		if ids[id] {
			t.Fatalf("history includes %s", id)
		}
	}
	found := decode[historyView](t, do(t, http.MethodGet, "/api/history?q=ZeBra-Token"))
	if found.Total != 1 || len(found.Items) != 1 || found.Items[0].ID != "c-v1" {
		t.Fatalf("keyword %#v", found)
	}
	held := decode[historyView](t, do(t, http.MethodGet, "/api/history?status=held"))
	if held.Total != 1 || held.Items[0].ID != "c-held" {
		t.Fatalf("status %#v", held)
	}

	after := snapshot(t, db)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("GET requests mutated the store")
	}
	_ = home
}

// TestBoardViewAndFolders covers the v15 open-folder board: view query,
// both panels, folder descriptions, deterministic project paper, and the
// absence of texture, crease, and sticky-note markup.
func TestBoardViewAndFolders(t *testing.T) {
	t.Chdir(t.TempDir())
	db, _ := seedCurrent(t)
	before := snapshot(t, db)

	project := do(t, http.MethodGet, "/?view=project")
	if project.Code != http.StatusOK {
		t.Fatalf("project status %d", project.Code)
	}
	body := project.Body.String()
	if !strings.Contains(body, `data-view="project"`) {
		t.Fatal("project query did not set data-view")
	}
	assertBothPanels(t, body)
	bogus := do(t, http.MethodGet, "/?view=bogus").Body.String()
	if !strings.Contains(bogus, `data-view="status"`) {
		t.Fatal("illegal view did not fall back to status")
	}
	assertBothPanels(t, bogus)
	plain := do(t, http.MethodGet, "/").Body.String()
	if !strings.Contains(plain, `data-view="status"`) {
		t.Fatal("missing view query did not render status")
	}
	if !strings.Contains(body, `id="tab-detail" checked`) || strings.Contains(body, `id="tab-overview" checked`) {
		t.Fatal("explicit project view did not open the detail pane")
	}
	statusPage := do(t, http.MethodGet, "/?view=status").Body.String()
	if !strings.Contains(statusPage, `data-view="status"`) || !strings.Contains(statusPage, `id="tab-detail" checked`) || strings.Contains(statusPage, `id="tab-overview" checked`) {
		t.Fatal("explicit status view did not open the detail pane")
	}
	if strings.Contains(plain, `id="tab-detail" checked`) || !strings.Contains(plain, `id="tab-overview" checked`) {
		t.Fatal("page without a view query should stay on the overview")
	}
	if strings.Contains(bogus, `id="tab-detail" checked`) {
		t.Fatal("illegal view query opened the detail pane")
	}
	assertContains(t, plain,
		`href="?view=status"`, `href="?view=project"`,
		`class="cx-nav"`, `class="cx-seg"`,
		`localStorage.getItem("cardex.view")`,
		`history.replaceState`,
		`if (document.documentElement.dataset.switching) { return; }`,
	)
	start := strings.Index(plain, "setInterval(function () {")
	if start < 0 {
		t.Fatal("missing refresh interval")
	}
	guard := "if (document.documentElement.dataset.switching) { return; }"
	rest := plain[start:]
	if !strings.HasPrefix(strings.TrimSpace(rest[len("setInterval(function () {"):]), guard) {
		t.Fatal("switching guard is not the first line of the refresh callback")
	}

	for _, page := range []string{body, bogus} {
		assertFolderCopy(t, page)
		for _, banned := range []string{"<filter", "feTurbulence", "cardex-tex-", "sticky-note", "postit", `class="note"`, `class="logo"`} {
			if strings.Contains(page, banned) {
				t.Fatalf("page contains %q", banned)
			}
		}
		if strings.Contains(strings.ReplaceAll(page, "--of-crease", ""), "of-crease") {
			t.Fatal("page has a visible of-crease")
		}
		if strings.Contains(page, "filter:") {
			t.Fatal("page uses a CSS filter")
		}
	}
	assertContains(t, plain,
		"status waiting count 1",
		"waiting c-wait reason blocked by c-merge on calc.go Answer",
		"attempt a-run",
		"claim calc.go Answer",
		"merge c-merge",
		"card c-ready status ready",
		"question q-open",
		"objective o-live status active",
	)

	again := do(t, http.MethodGet, "/?view=project").Body.String()
	if paperClass(t, body) != paperClass(t, again) {
		t.Fatalf("paper changed across requests: %s vs %s", paperClass(t, body), paperClass(t, again))
	}

	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	db2, err := store.Open(filepath.Join(home, "cardex.db"))
	must(t, err)
	t.Cleanup(func() { _ = db2.Close() })
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c", "d"} {
		must(t, db2.CreateProject(ctx, &model.Project{ID: id, RepoPath: home}))
	}
	// Project names sort into the effect-image order. Paper follows that
	// display order, skipping a colour that matches the left neighbour.
	order := []struct{ id, project string }{
		{"shop-web", "a"},
		{"pay-svc", "b"},
		{"search-idx", "c"},
		{"ops-tools", "d"},
	}
	for _, item := range order {
		must(t, db2.CreateObjective(ctx, &model.Objective{
			ID: item.id, Project: item.project, Title: item.id + " goal sentence",
			Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
		}))
		must(t, db2.CreateCard(ctx, &model.Card{
			ID: "c-" + item.id, Objective: item.id, Title: item.id + " card", Kind: model.KindDev, Status: model.CardReady,
		}))
	}
	seeded := do(t, http.MethodGet, "/?view=project").Body.String()
	classes := projectPaperClasses(t, seeded)
	if len(classes) != 4 {
		t.Fatalf("project folders %v", classes)
	}
	for i := 1; i < len(classes); i++ {
		if classes[i] == classes[i-1] {
			t.Fatalf("adjacent project folders share %s", classes[i])
		}
	}
	want := []string{"g-pc-pistachio", "g-pc-mauve", "g-pc-kraft", "g-pc-manila"}
	for i, class := range want {
		if classes[i] != class {
			t.Fatalf("folder %d class %s, want %s (%v)", i, classes[i], class, classes)
		}
	}
	if !strings.Contains(seeded, `class="of-desc" title="shop-web goal sentence"`) {
		t.Fatal("project description missing")
	}

	after := snapshot(t, db)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("view requests mutated the store")
	}
}

func TestReviewFolderSeparateFromStats(t *testing.T) {
	if statusGroup["reviewing"] != "running" || groupOf("reviewing") != "running" {
		t.Fatal("statusGroup changed; reviewing must still count as running")
	}
	if folderGroup("reviewing") != "review" {
		t.Fatalf("folder group %s", folderGroup("reviewing"))
	}
	t.Chdir(t.TempDir())
	db, home := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-live", Project: "p1", Title: "退款流程",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-review", Objective: "o-live", Title: "退款流程状态机", Kind: model.KindDev, Status: model.CardReviewing,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-run", Objective: "o-live", Title: "支付回调幂等改造", Kind: model.KindDev, Status: model.CardRunning,
	}))

	body := do(t, http.MethodGet, "/?view=status").Body.String()
	review := folderSection(t, body, "review")
	if !strings.Contains(review, "g-review") || !strings.Contains(review, "复核") || !strings.Contains(review, "交叉评审中") || !strings.Contains(review, "退款流程状态机") {
		t.Fatalf("review folder missing copy: %s", review)
	}
	running := folderSection(t, body, "running")
	if strings.Contains(running, "退款流程状态机") || strings.Contains(running, "c-review") {
		t.Fatal("reviewing card was filed in the running folder")
	}

	view := decode[currentView](t, do(t, http.MethodGet, "/api/work"))
	var runningCount int
	for _, g := range view.Groups {
		if g.Group == "review" {
			t.Fatal("stats gained a review group")
		}
		if g.Group == "running" {
			runningCount = g.Count
		}
	}
	if runningCount != 2 {
		t.Fatalf("running stat count %d, want 2 (running + reviewing)", runningCount)
	}
}

func TestMotionRestoresBeforeMeasure(t *testing.T) {
	t.Chdir(t.TempDir())
	_, _ = openHome(t)
	body := do(t, http.MethodGet, "/").Body.String()
	if strings.Contains(body, ".finish()") {
		t.Fatal("view switch finishes animations and keeps their fill")
	}
	if !strings.Contains(body, ".of-face.out{display:none;") {
		t.Fatal("outer face is painted while the folder is resting")
	}
	swAt := strings.Index(body, "function switchView")
	measureAt := strings.Index(body, "function measure")
	releaseAt := strings.Index(body, "function releaseMotion")
	if swAt < 0 || measureAt < 0 || releaseAt < 0 || releaseAt > swAt {
		t.Fatal("missing motion helpers")
	}
	sw := body[swAt:measureAt]
	if !strings.Contains(sw, "releaseMotion") {
		t.Fatal("switchView does not release the previous motion before measuring")
	}
	dropAt := strings.Index(body, "function dropAnim")
	if dropAt < 0 || dropAt > releaseAt || !strings.Contains(body[dropAt:swAt], ".cancel()") {
		t.Fatal("releaseMotion does not cancel animations")
	}
	settleAt := strings.Index(body, "function settleOpen")
	if settleAt < 0 || settleAt > releaseAt {
		t.Fatal("missing settleOpen")
	}
	relFn := body[releaseAt:swAt]
	settleCall := strings.Index(relFn, "settleOpen()")
	cancelAll := strings.Index(relFn, "getAnimations")
	if settleCall < 0 || cancelAll < 0 || settleCall > cancelAll {
		t.Fatal("releaseMotion cancels animations before the open motion has settled")
	}
	settleFn := body[settleAt:releaseAt]
	del := strings.Index(settleFn, "delete root.dataset.open")
	unflip := strings.Index(settleFn, `classList.remove("is-flipping")`)
	dropOwn := strings.Index(settleFn, "pending.forEach(dropAnim)")
	if del < 0 || unflip < 0 || dropOwn < 0 || del > dropOwn || unflip > dropOwn {
		t.Fatal("settleOpen cancels the open animation before leaving the open pose")
	}
	playAt := strings.Index(body, "function playOpen")
	play := body[playAt:]
	shown := strings.Index(play, "boardShown()")
	marker := strings.Index(play, `sessionStorage.setItem("cardex.folderOpen"`)
	if shown < 0 || marker < 0 || shown > marker {
		t.Fatal("open marker is written before the folders are visible")
	}
	if strings.Contains(play, "getAnimations()") {
		t.Fatal("open cleanup cancels animations it did not start")
	}
	if !strings.Contains(play, "openTicket") || !strings.Contains(play, "mine.forEach") {
		t.Fatal("open cleanup is not limited to its own animations")
	}
}

func folderSection(t *testing.T, body, group string) string {
	t.Helper()
	needle := `data-group="` + group + `"`
	i := strings.Index(body, needle)
	if i < 0 {
		t.Fatalf("missing folder %s", group)
	}
	start := strings.LastIndex(body[:i], "<section")
	endRel := strings.Index(body[i:], "</section>")
	if start < 0 || endRel < 0 {
		t.Fatalf("unclosed folder %s", group)
	}
	return body[start : i+endRel]
}

func TestPaperForSkipsNeighbour(t *testing.T) {
	examples := map[string]string{
		"shop-web":   "pistachio",
		"pay-svc":    "mauve",
		"search-idx": "kraft",
		"ops-tools":  "manila",
	}
	for id, name := range examples {
		got := projectPaper[paperFor(id, -1)]
		if got != name {
			t.Fatalf("%s paper %s, want %s", id, got, name)
		}
	}
	prev := paperFor("shop-web", -1)
	id := ""
	for i := 0; i < 10000; i++ {
		id = "collide-" + strconv.Itoa(i)
		if int(fnv1a32(id)%uint32(len(projectPaper))) == prev {
			break
		}
	}
	if int(fnv1a32(id)%uint32(len(projectPaper))) != prev {
		t.Fatal("did not find a colliding id")
	}
	got := paperFor(id, prev)
	if got == prev || got != (prev+1)%len(projectPaper) {
		t.Fatalf("collision paper %d, prev %d", got, prev)
	}
	if paperFor(id, -1) == paperFor(id, prev) {
		t.Fatal("skip did not change the collided index")
	}
}

func TestFaviconRoutesReadOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	_, _ = openHome(t)
	routes := []struct{ path, name, ctype string }{
		{"/favicon.ico", "static/favicon.ico", "image/x-icon"},
		{"/favicon.svg", "static/favicon.svg", "image/svg+xml"},
		{"/apple-touch-icon.png", "static/apple-touch-icon.png", "image/png"},
	}
	for _, route := range routes {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := do(t, method, route.path)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s: %d", method, route.path, rec.Code)
			}
		}
		rec := do(t, http.MethodGet, route.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", route.path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != route.ctype {
			t.Fatalf("%s content-type %q", route.path, got)
		}
		want, err := staticFS.ReadFile(route.name)
		must(t, err)
		if rec.Body.String() != string(want) {
			t.Fatalf("%s body mismatch (%d vs %d)", route.path, rec.Body.Len(), len(want))
		}
	}
}

func assertBothPanels(t *testing.T, body string) {
	t.Helper()
	assertContains(t, body, `data-panel="status"`, `data-panel="project"`, `id="board"`)
}

func assertFolderCopy(t *testing.T, body string) {
	t.Helper()
	sections := strings.Count(body, `<section class="of `)
	descs := strings.Count(body, `class="of-desc"`)
	if sections == 0 || descs < sections {
		t.Fatalf("folders %d descriptions %d", sections, descs)
	}
	for _, desc := range []string{
		"等待分派给工具的卡",
		"工具正在执行",
		"等待或已合并",
	} {
		if !strings.Contains(body, desc) {
			t.Fatalf("missing group description %q", desc)
		}
	}
}

func paperClass(t *testing.T, body string) string {
	t.Helper()
	classes := projectPaperClasses(t, body)
	if len(classes) != 1 {
		t.Fatalf("expected one project folder, got %v", classes)
	}
	return classes[0]
}

func projectPaperClasses(t *testing.T, body string) []string {
	t.Helper()
	i := strings.Index(body, `data-panel="project"`)
	if i < 0 {
		t.Fatal("missing project panel")
	}
	panel := body[i:]
	if j := strings.Index(panel, `<span class="k">`); j >= 0 {
		panel = panel[:j]
	}
	var classes []string
	rest := panel
	for {
		k := strings.Index(rest, `<section class="of `)
		if k < 0 {
			break
		}
		rest = rest[k+len(`<section class="of `):]
		end := strings.Index(rest, `"`)
		if end < 0 {
			t.Fatal("unclosed folder class")
		}
		class := rest[:end]
		if strings.Contains(class, "g-pc-") {
			classes = append(classes, class[strings.Index(class, "g-pc-"):])
		}
		rest = rest[end:]
	}
	return classes
}

// TestPendingQuestionsOnOpenObjectives is the regression for unanswered
// questions on active, paused, and done_candidate objectives. It drives
// Handler for GET / and GET /api/work. Paused and done_candidate stay out
// of active work and out of history.
func TestPendingQuestionsOnOpenObjectives(t *testing.T) {
	t.Chdir(t.TempDir())
	db, home := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}))

	for _, o := range []model.Objective{
		{ID: "o-active", Title: "live work", Status: model.ObjectiveActive},
		{ID: "o-paused", Title: "budget pause", Status: model.ObjectivePaused},
		{ID: "o-cand", Title: "waiting confirm", Status: model.ObjectiveDoneCandidate},
		{ID: "o-done", Title: "finished", Status: model.ObjectiveDone},
		{ID: "o-canceled", Title: "stopped", Status: model.ObjectiveCanceled},
	} {
		o.Project = "p1"
		o.Mode = model.ModeManual
		o.FreezeMode = model.FreezeSafe
		must(t, db.CreateObjective(ctx, &o))
	}

	for _, c := range []*model.Card{
		{ID: "c-active-wait", Objective: "o-active", Title: "active waiting", Kind: model.KindDev, Status: model.CardWaiting, WaitReason: "blocked on review"},
		{ID: "c-active-run", Objective: "o-active", Title: "active running", Kind: model.KindDev, Status: model.CardRunning, Claims: []model.Claim{{Path: "live.go", Symbol: "Run"}}},
		{ID: "c-active-merge", Objective: "o-active", Title: "active merge", Kind: model.KindDev, Status: model.CardMergeQueued},
		{ID: "c-active-paused", Objective: "o-active", Title: "paused card on live", Kind: model.KindDev, Status: model.CardPaused},
		{ID: "c-active-held", Objective: "o-active", Title: "held card on live", Kind: model.KindDev, Status: model.CardPaused, Legacy: model.Legacy{Status: "held", Reason: "operator hold"}},
		{ID: "c-paused-wait", Objective: "o-paused", Title: "waiting on paused", Kind: model.KindDev, Status: model.CardWaiting, WaitReason: "paused objective wait"},
		{ID: "c-paused-run", Objective: "o-paused", Title: "running on paused", Kind: model.KindDev, Status: model.CardRunning, Claims: []model.Claim{{Path: "paused.go", Symbol: "PausedSym"}}},
		{ID: "c-paused-merge", Objective: "o-paused", Title: "merge on paused", Kind: model.KindDev, Status: model.CardMergeQueued},
		{ID: "c-cand-wait", Objective: "o-cand", Title: "waiting on candidate", Kind: model.KindDev, Status: model.CardWaiting, WaitReason: "candidate wait"},
		{ID: "c-cand-run", Objective: "o-cand", Title: "running on candidate", Kind: model.KindDev, Status: model.CardRunning, Claims: []model.Claim{{Path: "cand.go", Symbol: "CandSym"}}},
		{ID: "c-cand-merge", Objective: "o-cand", Title: "merge on candidate", Kind: model.KindDev, Status: model.CardMergeQueued},
	} {
		must(t, db.CreateCard(ctx, c))
	}

	started := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	for _, a := range []model.Attempt{
		{ID: "a-active", Card: "c-active-run"},
		{ID: "a-paused", Card: "c-paused-run"},
		{ID: "a-cand", Card: "c-cand-run"},
	} {
		a.Route = model.Route{Channel: "ch", Model: "fake"}
		a.StartedAt = started
		must(t, db.CreateAttempt(ctx, &a))
	}

	questions := []struct {
		id, objective, text, answer string
		kind                        model.QuestionKind
		keep                        bool
	}{
		{id: "q-active-freeze", objective: "o-active", kind: model.QuestionFreeze, text: "freeze the live module?", keep: true},
		{id: "q-active-reopen", objective: "o-active", kind: model.QuestionReopen, text: "reopen the live node?", keep: true},
		{id: "q-paused-budget", objective: "o-paused", kind: model.QuestionBudget, text: "raise the paused budget?", keep: true},
		{id: "q-paused-refusal", objective: "o-paused", kind: model.QuestionRefusal, text: "accept the paused refusal?", keep: true},
		{id: "q-cand-done", objective: "o-cand", kind: model.QuestionDone, text: "confirm the candidate is done?", keep: true},
		{id: "q-cand-breaker", objective: "o-cand", kind: model.QuestionBreaker, text: "breaker on the candidate node?", keep: true},
		{id: "q-cand-custom", objective: "o-cand", kind: model.QuestionCustom, text: "custom note on the candidate?", keep: true},
		{id: "q-active-answered", objective: "o-active", kind: model.QuestionBudget, text: "settled active budget", answer: "continue", keep: false},
		{id: "q-paused-answered", objective: "o-paused", kind: model.QuestionDone, text: "settled paused done", answer: "no", keep: false},
		{id: "q-cand-answered", objective: "o-cand", kind: model.QuestionCustom, text: "settled candidate custom", answer: "later", keep: false},
		{id: "q-done-open", objective: "o-done", kind: model.QuestionDone, text: "unanswered on a done objective", keep: false},
		{id: "q-canceled-open", objective: "o-canceled", kind: model.QuestionBudget, text: "unanswered on a canceled objective", keep: false},
	}
	for _, q := range questions {
		must(t, db.CreateQuestion(ctx, &model.Question{
			ID: q.id, Objective: q.objective, Kind: q.kind, Text: q.text, Answer: q.answer,
		}))
	}

	hiddenWork := []string{
		"objective o-paused", "objective o-cand", "objective o-done", "objective o-canceled",
		"card c-active-paused", "card c-active-held",
		"card c-paused-wait", "card c-paused-run", "card c-paused-merge",
		"card c-cand-wait", "card c-cand-run", "card c-cand-merge",
		"waiting c-paused-wait", "waiting c-cand-wait",
		"attempt a-paused", "attempt a-cand",
		"merge c-paused-merge", "merge c-cand-merge",
		"PausedSym", "CandSym",
	}

	for _, path := range []string{"/", "/api/work"} {
		rec := do(t, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d body %s", path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, q := range questions {
			marker := "question " + q.id
			if q.keep {
				if path == "/" && !strings.Contains(body, marker+" "+q.text) {
					t.Fatalf("GET %s missing %s %q", path, q.id, q.text)
				}
				continue
			}
			if strings.Contains(body, q.id) || strings.Contains(body, q.text) {
				t.Fatalf("GET %s still shows dropped question %s", path, q.id)
			}
		}
		for _, hidden := range hiddenWork {
			if strings.Contains(body, hidden) {
				t.Fatalf("GET %s contains %s", path, hidden)
			}
		}
		if path == "/" {
			assertContains(t, body,
				"objective o-active",
				"card c-active-wait", "card c-active-run", "card c-active-merge",
				"waiting c-active-wait", "attempt a-active", "merge c-active-merge",
				"claim live.go Run",
			)
			continue
		}

		view := decode[currentView](t, rec)
		if len(view.Objectives) != 1 || view.Objectives[0].ID != "o-active" {
			t.Fatalf("objectives %#v", view.Objectives)
		}
		wantCards := map[string]bool{"c-active-wait": true, "c-active-run": true, "c-active-merge": true}
		if len(view.Cards) != len(wantCards) {
			t.Fatalf("cards %#v", view.Cards)
		}
		for _, c := range view.Cards {
			if !wantCards[c.ID] {
				t.Fatalf("unexpected card %s", c.ID)
			}
		}
		if len(view.Waiting) != 1 || view.Waiting[0].ID != "c-active-wait" {
			t.Fatalf("waiting %#v", view.Waiting)
		}
		if len(view.RunningAttempts) != 1 || view.RunningAttempts[0].ID != "a-active" || view.RunningAttempts[0].Card != "c-active-run" {
			t.Fatalf("running %#v", view.RunningAttempts)
		}
		if len(view.MergeQueue) != 1 || view.MergeQueue[0].ID != "c-active-merge" {
			t.Fatalf("merge %#v", view.MergeQueue)
		}
		if got := countOf(view.StatusCounts, "waiting"); got != 1 {
			t.Fatalf("waiting count %d", got)
		}
		if got := countOf(view.StatusCounts, "paused"); got != 0 {
			t.Fatalf("paused count %d", got)
		}
		if got := countOf(view.StatusCounts, "running"); got != 1 {
			t.Fatalf("running count %d", got)
		}
		if got := countOf(view.StatusCounts, "merge_queued"); got != 1 {
			t.Fatalf("merge count %d", got)
		}
		gotQ := map[string]questionBrief{}
		for _, q := range view.PendingQuestions {
			if _, dup := gotQ[q.ID]; dup {
				t.Fatalf("duplicate pending question %s", q.ID)
			}
			gotQ[q.ID] = q
		}
		for _, q := range questions {
			got, ok := gotQ[q.id]
			if q.keep {
				if !ok || got.Objective != q.objective || got.Text != q.text {
					t.Fatalf("pending %s: ok=%v got=%#v", q.id, ok, got)
				}
				delete(gotQ, q.id)
				continue
			}
			if ok {
				t.Fatalf("dropped question %s is pending", q.id)
			}
		}
		if len(gotQ) != 0 {
			t.Fatalf("extra pending questions %#v", gotQ)
		}
	}

	histBody := do(t, http.MethodGet, "/history").Body.String()
	assertContains(t, histBody, "history objective o-done", "history objective o-canceled", "history card c-active-held")
	for _, hidden := range []string{"history objective o-paused", "history objective o-cand", "history objective o-active", "history card c-active-paused"} {
		if strings.Contains(histBody, hidden) {
			t.Fatalf("history html contains %s", hidden)
		}
	}
	hist := decode[historyView](t, do(t, http.MethodGet, "/api/history"))
	ids := itemIDs(hist.Items)
	for _, id := range []string{"o-done", "o-canceled", "c-active-held"} {
		if !ids[id] {
			t.Fatalf("history missing %s in %#v", id, hist.Items)
		}
	}
	for _, id := range []string{"o-active", "o-paused", "o-cand", "c-active-paused", "c-paused-wait", "c-cand-merge"} {
		if ids[id] {
			t.Fatalf("history includes %s", id)
		}
	}
}

func TestInboxExcludesPausedQuestions(t *testing.T) {
	t.Chdir(t.TempDir())
	db, home := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}))
	for _, o := range []model.Objective{
		{ID: "o-live", Title: "live", Status: model.ObjectiveActive},
		{ID: "o-paused", Title: "held", Status: model.ObjectivePaused},
		{ID: "o-cand", Title: "candidate", Status: model.ObjectiveDoneCandidate},
	} {
		o.Project = "p1"
		o.Mode = model.ModeManual
		o.FreezeMode = model.FreezeSafe
		must(t, db.CreateObjective(ctx, &o))
	}
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-paused", Objective: "o-live", Title: "paused card", Kind: model.KindDev, Status: model.CardPaused,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-live", Objective: "o-live", Title: "live card", Kind: model.KindDev, Status: model.CardNeedsInput,
	}))
	for _, q := range []model.Question{
		{ID: "q-live", Objective: "o-live", Scope: "c-live", ScopeKind: "card", Kind: model.QuestionCustom, Text: "live question"},
		{ID: "q-paused-obj", Objective: "o-paused", Kind: model.QuestionBudget, Text: "paused objective question"},
		{ID: "q-paused-card", Objective: "o-live", Scope: "c-paused", ScopeKind: "card", Kind: model.QuestionCustom, Text: "paused card question"},
		{ID: "q-cand", Objective: "o-cand", Kind: model.QuestionDone, Text: "candidate question"},
	} {
		must(t, db.CreateQuestion(ctx, &q))
	}

	view := decode[currentView](t, do(t, http.MethodGet, "/api/work"))
	if view.PausedQuestionCount != 2 {
		t.Fatalf("paused_question_count %d", view.PausedQuestionCount)
	}
	gotInbox := map[string]bool{}
	for _, q := range view.Inbox {
		gotInbox[q.ID] = true
	}
	if !gotInbox["q-live"] || !gotInbox["q-cand"] || gotInbox["q-paused-obj"] || gotInbox["q-paused-card"] {
		t.Fatalf("default inbox %#v", view.Inbox)
	}
	gotPending := map[string]bool{}
	for _, q := range view.PendingQuestions {
		gotPending[q.ID] = true
	}
	for _, id := range []string{"q-live", "q-cand", "q-paused-obj", "q-paused-card"} {
		if !gotPending[id] {
			t.Fatalf("pending_questions lost %s: %#v", id, view.PendingQuestions)
		}
	}

	html := do(t, http.MethodGet, "/").Body.String()
	_, inboxHTML, found := strings.Cut(html, `id="pane-input"`)
	if !found {
		t.Fatal("missing inbox pane")
	}
	inboxHTML, _, _ = strings.Cut(inboxHTML, `id="pane-detail"`)
	if !strings.Contains(inboxHTML, "q-live") || strings.Contains(inboxHTML, "q-paused-obj") || strings.Contains(inboxHTML, "q-paused-card") {
		t.Fatalf("default html inbox leaked paused questions: %s", inboxHTML)
	}
	if !strings.Contains(html, "另有 2 个问题属于已暂停的目标或卡，这里不列出。") {
		t.Fatalf("html missing paused question count")
	}

	opt := decode[currentView](t, do(t, http.MethodGet, "/api/work?include_paused=1"))
	if opt.PausedQuestionCount != 2 {
		t.Fatalf("opt-in paused_question_count %d", opt.PausedQuestionCount)
	}
	gotInbox = map[string]bool{}
	for _, q := range opt.Inbox {
		gotInbox[q.ID] = true
	}
	for _, id := range []string{"q-live", "q-cand", "q-paused-obj", "q-paused-card"} {
		if !gotInbox[id] {
			t.Fatalf("include_paused inbox missing %s: %#v", id, opt.Inbox)
		}
	}
}

func TestHistoryPages(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "obj-page-done", Project: "p", Title: "finished objective",
		Status: model.ObjectiveDone, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.WithTx(ctx, func(ctx context.Context) error {
		for i := 0; i < 60; i++ {
			id := pageID(i)
			title := "plain"
			status := model.CardDone
			if i == 3 || i == 57 {
				title = "zebra-token hit"
			}
			if i >= 57 {
				status = model.CardCanceled
			}
			card := &model.Card{
				ID: id, Objective: "obj-page-done", Title: title, Kind: model.KindDev, Status: status,
				Legacy: model.Legacy{SourcePath: "v1/" + id},
			}
			if err := db.CreateCard(ctx, card); err != nil {
				return err
			}
		}
		return nil
	}))

	page1 := decode[historyView](t, do(t, http.MethodGet, "/api/history"))
	page2 := decode[historyView](t, do(t, http.MethodGet, "/api/history?page=2"))
	if page1.PageSize != historyPageSize || page1.Total != 61 || len(page1.Items) != historyPageSize {
		t.Fatalf("page1 total=%d len=%d size=%d", page1.Total, len(page1.Items), page1.PageSize)
	}
	if len(page2.Items) == 0 || len(page2.Items) >= page1.Total {
		t.Fatalf("page2 len=%d total=%d", len(page2.Items), page2.Total)
	}
	seen := itemIDs(page1.Items)
	for _, item := range page2.Items {
		if seen[item.ID] {
			t.Fatalf("page2 repeats %s", item.ID)
		}
	}
	html1 := do(t, http.MethodGet, "/history").Body.String()
	html2 := do(t, http.MethodGet, "/history?page=2").Body.String()
	if strings.Contains(html1, "page-059") || !strings.Contains(html2, "page-059") {
		t.Fatal("html pages did not split page-059 onto the later page")
	}
	if strings.Contains(html2, "page-000") {
		t.Fatal("later html page repeats page-000")
	}

	kw := decode[historyView](t, do(t, http.MethodGet, "/api/history?q=ZeBra-Token"))
	kwIDs := itemIDs(kw.Items)
	if kw.Total != 2 || !kwIDs["page-003"] || !kwIDs["page-057"] {
		t.Fatalf("keyword %#v", kw.Items)
	}
	st := decode[historyView](t, do(t, http.MethodGet, "/api/history?status=canceled"))
	if st.Total != 3 {
		t.Fatalf("canceled total %d %#v", st.Total, st.Items)
	}
	for _, item := range st.Items {
		if item.Status != "canceled" {
			t.Fatalf("status filter returned %s %s", item.ID, item.Status)
		}
	}
}

func TestDefaultExcludes3000History(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-live", Project: "p", Title: "live work",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-hist", Project: "p", Title: "imported history",
		Status: model.ObjectiveDone, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "live-card", Objective: "o-live", Title: "visible now", Kind: model.KindDev, Status: model.CardReady,
	}))
	must(t, db.WithTx(ctx, func(ctx context.Context) error {
		for i := 0; i < 3000; i++ {
			id := bulkID(i)
			card := &model.Card{
				ID: id, Objective: "o-hist", Title: "old " + id, Kind: model.KindDev, Status: model.CardDone,
				Legacy: model.Legacy{Status: "done", SourcePath: "v1/" + id},
			}
			if err := db.CreateCard(ctx, card); err != nil {
				return err
			}
		}
		return nil
	}))

	for run := 1; run <= 2; run++ {
		for _, path := range []string{"/", "/api/work"} {
			start := time.Now()
			rec := do(t, http.MethodGet, path)
			elapsed := time.Since(start)
			if rec.Code != http.StatusOK {
				t.Fatalf("run %d %s status %d", run, path, rec.Code)
			}
			text := rec.Body.String()
			if strings.Contains(text, "bulk-") {
				t.Fatalf("run %d %s contains a historical card", run, path)
			}
			if !strings.Contains(text, "live-card") {
				t.Fatalf("run %d %s missing live card", run, path)
			}
			if elapsed >= 200*time.Millisecond {
				t.Fatalf("run %d %s took %s", run, path, elapsed)
			}
			excerpt := text
			if len(excerpt) > 180 {
				excerpt = excerpt[:180]
			}
			t.Logf("run=%d path=%s elapsed=%s excerpt=%q", run, path, elapsed, excerpt)
		}
	}
}

func TestHomeFlagOverridesEnv(t *testing.T) {
	envHome := t.TempDir()
	flagHome := t.TempDir()
	t.Cleanup(CloseDB)
	seedCard(t, envHome, "only-env")
	seedCard(t, flagHome, "only-flag")
	t.Setenv("CARDEX_HOME", envHome)
	old := os.Args
	os.Args = []string{"cardex", "--home", flagHome, "serve"}
	t.Cleanup(func() { os.Args = old })

	body := do(t, http.MethodGet, "/api/work").Body.String()
	if !strings.Contains(body, "only-flag") || strings.Contains(body, "only-env") {
		t.Fatalf("flag home not selected: %s", body)
	}

	eqHome := t.TempDir()
	t.Cleanup(CloseDB)
	seedCard(t, eqHome, "only-eq")
	os.Args = []string{"cardex", "--home=" + eqHome, "serve"}
	body = do(t, http.MethodGet, "/api/work").Body.String()
	if !strings.Contains(body, "only-eq") || strings.Contains(body, "only-flag") {
		t.Fatalf("--home= not selected: %s", body)
	}
}

func TestDesignTreeKeepsParentAndLayer(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p-tree", RepoPath: t.TempDir()}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-tree", Project: "p-tree", Title: "nested design",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateNode(ctx, &model.DesignNode{
		ID: "d-root", Objective: "o-tree", Layer: model.LayerDirection, Status: model.NodeDrafting,
	}))
	must(t, db.CreateNode(ctx, &model.DesignNode{
		ID: "m-mid", Objective: "o-tree", Parent: "d-root", Layer: model.LayerModule, Status: model.NodeFrozen,
	}))
	must(t, db.CreateNode(ctx, &model.DesignNode{
		ID: "det-leaf", Objective: "o-tree", Parent: "m-mid", Layer: model.LayerDetail, Status: model.NodeDrafting,
	}))

	for _, path := range []string{"/", "/api/work"} {
		t.Run(path, func(t *testing.T) {
			rec := do(t, http.MethodGet, path)
			if path == "/" {
				body := rec.Body.String()
				assertContains(t, body,
					"node d-root status drafting open_questions 0 parent  layer direction",
					"node m-mid status frozen open_questions 0 parent d-root layer module",
					"node det-leaf status drafting open_questions 0 parent m-mid layer detail",
				)
				assertNested(t, body, "d-root", "m-mid")
				assertNested(t, body, "m-mid", "det-leaf")
				return
			}
			view := decode[currentView](t, rec)
			if len(view.Objectives) != 1 || len(view.Objectives[0].Nodes) != 1 {
				t.Fatalf("roots %#v", view.Objectives)
			}
			root := view.Objectives[0].Nodes[0]
			if root.ID != "d-root" || root.Parent != "" || root.Layer != "direction" || len(root.Children) != 1 {
				t.Fatalf("direction %#v", root)
			}
			mid := root.Children[0]
			if mid.ID != "m-mid" || mid.Parent != "d-root" || mid.Layer != "module" || len(mid.Children) != 1 {
				t.Fatalf("module %#v", mid)
			}
			leaf := mid.Children[0]
			if leaf.ID != "det-leaf" || leaf.Parent != "m-mid" || leaf.Layer != "detail" || len(leaf.Children) != 0 {
				t.Fatalf("detail %#v", leaf)
			}
		})
	}
}

func TestCardShowsOutcomeEvidence(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p-ev", RepoPath: t.TempDir()}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-ev", Project: "p-ev", Title: "evidence",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-evidence", Objective: "o-ev", Title: "evidence card", Kind: model.KindDev, Status: model.CardRunning,
	}))
	reason := model.RouteReason{
		Filtered: []model.FilteredCandidate{{Channel: "ch", Model: "m", Reason: "evidence-route"}},
	}
	must(t, db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-unset", Card: "c-evidence", Index: 0, RouteReason: reason,
		Outcome: model.OutcomePassed, ErrorExcerpt: "unset-excerpt",
	}))
	must(t, db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-zero", Card: "c-evidence", Index: 1, RouteReason: reason,
		Exit: intPtr(0), BaseCommit: "base-zero", HeadCommit: "head-zero",
		Outcome: model.OutcomePassed, ErrorExcerpt: "zero-excerpt",
	}))
	must(t, db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-seven", Card: "c-evidence", Index: 2, RouteReason: reason,
		Exit: intPtr(7), BaseCommit: "base-seven", HeadCommit: "head-seven",
		Outcome: model.OutcomeTestsFailed, ErrorExcerpt: "seven-excerpt",
	}))
	must(t, db.AppendEvent(ctx, &model.Event{
		ID: "e-zero", Entity: "attempt:a-zero", Type: "zeroed", Data: json.RawMessage(`{"n":0}`),
	}))
	must(t, db.AppendEvent(ctx, &model.Event{
		ID: "e-seven", Entity: "attempt:a-seven", Type: "harvested", Data: json.RawMessage(`{"verdict":"pass-token"}`),
	}))
	must(t, db.AppendEvent(ctx, &model.Event{
		ID: "e-noise", Entity: "card:c-evidence", Type: "noise", Data: json.RawMessage(`{"nope":"card-event-noise"}`),
	}))

	for _, path := range []string{"/cards/c-evidence", "/api/cards/c-evidence"} {
		t.Run(path, func(t *testing.T) {
			rec := do(t, http.MethodGet, path)
			body := rec.Body.String()
			if strings.Contains(body, "card-event-noise") {
				t.Fatalf("unrelated event leaked: %s", body)
			}
			if path == "/cards/c-evidence" {
				unset := attemptSection(t, body, "a-unset")
				if strings.Contains(unset, "exit") {
					t.Fatalf("unset exit invented: %s", unset)
				}
				assertContains(t, unset, "outcome passed", "excerpt unset-excerpt", "evidence-route", `href="/attempts/a-unset/output.log"`)
				zero := attemptSection(t, body, "a-zero")
				assertContains(t, zero, "exit 0", "base base-zero", "head head-zero", "event zeroed", "&#34;n&#34;:0")
				seven := attemptSection(t, body, "a-seven")
				assertContains(t, seven, "outcome tests_failed", "excerpt seven-excerpt", "exit 7", "base base-seven", "head head-seven", "event harvested", "pass-token")
				return
			}
			card := decode[cardView](t, rec)
			unset := attemptByID(card.Attempts, "a-unset")
			if unset.Exit != nil || unset.BaseCommit != "" || unset.HeadCommit != "" || len(unset.Events) != 0 {
				t.Fatalf("unset %#v", unset)
			}
			if unset.Outcome != "passed" || unset.ErrorExcerpt != "unset-excerpt" || unset.LogTailURL != "/attempts/a-unset/output.log" {
				t.Fatalf("unset kept fields %#v", unset)
			}
			if !strings.Contains(body, `"exit":null`) {
				t.Fatalf("unset exit not null: %s", body)
			}
			zero := attemptByID(card.Attempts, "a-zero")
			if zero.Exit == nil || *zero.Exit != 0 || zero.BaseCommit != "base-zero" || zero.HeadCommit != "head-zero" {
				t.Fatalf("zero %#v", zero)
			}
			if len(zero.Events) != 1 || zero.Events[0].Type != "zeroed" || string(zero.Events[0].Data) != `{"n":0}` {
				t.Fatalf("zero events %#v", zero.Events)
			}
			seven := attemptByID(card.Attempts, "a-seven")
			if seven.Exit == nil || *seven.Exit != 7 || seven.BaseCommit != "base-seven" || seven.HeadCommit != "head-seven" {
				t.Fatalf("seven %#v", seven)
			}
			if seven.Outcome != "tests_failed" || seven.ErrorExcerpt != "seven-excerpt" {
				t.Fatalf("seven outcome %#v", seven)
			}
			if len(seven.Events) != 1 || seven.Events[0].Type != "harvested" || !strings.Contains(string(seven.Events[0].Data), "pass-token") {
				t.Fatalf("seven events %#v", seven.Events)
			}
		})
	}
}

func TestHistoryPageClamp(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p-page", RepoPath: t.TempDir()}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-page", Project: "p-page", Title: "paging",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.WithTx(ctx, func(ctx context.Context) error {
		for i := 0; i <= historyPageSize; i++ {
			id := "edge-" + leftPad(i, 3)
			if err := db.CreateCard(ctx, &model.Card{
				ID: id, Objective: "o-page", Title: id, Kind: model.KindDev, Status: model.CardDone,
				Legacy: model.Legacy{SourcePath: "v1/" + id},
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	cases := []struct {
		name     string
		page     string
		wantPage int
		wantID   string
		absent   string
	}{
		{"max int", "9223372036854775807", 2, "edge-050", "edge-000"},
		{"parse overflow", "9223372036854775808", 1, "edge-000", "edge-050"},
		{"negative", "-1", 1, "edge-000", "edge-050"},
		{"min int", "-9223372036854775808", 1, "edge-000", "edge-050"},
	}
	for _, tc := range cases {
		for _, prefix := range []string{"/history", "/api/history"} {
			t.Run(tc.name+" "+prefix, func(t *testing.T) {
				rec := do(t, http.MethodGet, prefix+"?page="+tc.page)
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
				}
				body := rec.Body.String()
				if !strings.Contains(body, tc.wantID) || strings.Contains(body, tc.absent) {
					t.Fatalf("page items want %s absent %s", tc.wantID, tc.absent)
				}
				if prefix == "/api/history" {
					view := decode[historyView](t, rec)
					if view.Page != tc.wantPage || view.Total != historyPageSize+1 {
						t.Fatalf("page=%d total=%d", view.Page, view.Total)
					}
					if tc.wantPage == 2 && len(view.Items) != 1 {
						t.Fatalf("last page len %d", len(view.Items))
					}
					return
				}
				marker := "page " + strconv.Itoa(tc.wantPage) + " page_size"
				if !strings.Contains(body, marker) {
					t.Fatalf("html missing %q", marker)
				}
			})
		}
	}
}

func TestHomeLastWins(t *testing.T) {
	old := os.Args
	t.Cleanup(func() { os.Args = old })
	envHome := t.TempDir()
	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Cleanup(CloseDB)
	seedCard(t, envHome, "env-only-card")
	seedCard(t, homeA, "home-a-card")
	seedCard(t, homeB, "home-b-card")
	t.Setenv("CARDEX_HOME", envHome)

	cases := []struct {
		name   string
		args   []string
		want   string
		absent []string
	}{
		{"serve example", []string{"cardex", "--home", homeA, "serve", "--home", homeB}, "home-b-card", []string{"home-a-card", "env-only-card"}},
		{"repeat spaced", []string{"cardex", "--home", homeA, "--home", homeB, "serve"}, "home-b-card", []string{"home-a-card", "env-only-card"}},
		{"repeat equals", []string{"cardex", "--home=" + homeA, "serve", "--home=" + homeB}, "home-b-card", []string{"home-a-card", "env-only-card"}},
		{"mixed spaced then equals", []string{"cardex", "--home", homeA, "serve", "--home=" + homeB}, "home-b-card", []string{"home-a-card", "env-only-card"}},
		{"mixed equals then spaced", []string{"cardex", "--home=" + homeA, "serve", "--home", homeB}, "home-b-card", []string{"home-a-card", "env-only-card"}},
		{"flag over env", []string{"cardex", "--home", homeA, "serve"}, "home-a-card", []string{"env-only-card", "home-b-card"}},
		{"env only", []string{"cardex", "serve"}, "env-only-card", []string{"home-a-card", "home-b-card"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = tc.args
			body := do(t, http.MethodGet, "/api/work").Body.String()
			if !strings.Contains(body, tc.want) {
				t.Fatalf("missing %s in %s", tc.want, body)
			}
			for _, id := range tc.absent {
				if strings.Contains(body, id) {
					t.Fatalf("body has %s, want %s", id, tc.want)
				}
			}
		})
	}
}

func TestQuotaUnknownVersusExhausted(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	reset := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	must(t, db.CreateChannel(ctx, &model.Channel{
		ID: "ch-quota", Runner: model.RunnerFake, Family: "fake", Tier: model.TierT1, Health: model.HealthOK,
		QuotaWindows: []model.QuotaWindow{
			{Name: "uncapped", Remaining: 0.9, Confidence: 0.2, ResetAt: reset},
			{Name: "empty", LimitTokens: 100, Remaining: 0, Confidence: 0.3, ResetAt: reset.Add(24 * time.Hour)},
			{Name: "partial", LimitRequests: 10, Remaining: 0.4, Confidence: 0.8, ResetAt: reset.Add(48 * time.Hour)},
		},
	}))

	for _, path := range []string{"/channels?tab=quota", "/api/channels"} {
		t.Run(path, func(t *testing.T) {
			rec := do(t, http.MethodGet, path)
			body := rec.Body.String()
			shown := body
			if i := strings.Index(body, "<main>"); i >= 0 {
				shown = body[i:]
				if j := strings.Index(shown, "</main>"); j >= 0 {
					shown = shown[:j]
				}
			}
			if strings.Contains(shown, "0.9") {
				t.Fatalf("uncapped remaining was shown: %s", shown)
			}
			if path == "/channels?tab=quota" {
				assertContains(t, body,
					"window uncapped remaining 未知 confidence 0.2 reset "+formatReset(reset),
					"window empty remaining 0 confidence 0.3 reset "+formatReset(reset.Add(24*time.Hour)),
					"window partial remaining 0.4 confidence 0.8 reset "+formatReset(reset.Add(48*time.Hour)),
				)
				uncapped := windowLine(t, body, "uncapped")
				if strings.Contains(uncapped, "remaining 0") {
					t.Fatalf("unknown rendered as zero: %s", uncapped)
				}
				empty := windowLine(t, body, "empty")
				if strings.Contains(empty, "未知") {
					t.Fatalf("exhausted rendered as unknown: %s", empty)
				}
				return
			}
			view := decode[channelsView](t, rec)
			ch := channelByID(view.Channels, "ch-quota")
			if len(ch.Windows) != 3 {
				t.Fatalf("windows %#v", ch.Windows)
			}
			uncapped, empty, partial := ch.Windows[0], ch.Windows[1], ch.Windows[2]
			if uncapped.Name != "uncapped" || uncapped.Remaining != nil || uncapped.Confidence != 0.2 || uncapped.ResetAt != formatReset(reset) {
				t.Fatalf("unknown %#v", uncapped)
			}
			if empty.Name != "empty" || empty.Remaining == nil || *empty.Remaining != 0 || empty.Confidence != 0.3 {
				t.Fatalf("exhausted %#v", empty)
			}
			if partial.Remaining == nil || *partial.Remaining != 0.4 || partial.Confidence != 0.8 || partial.ResetAt != formatReset(reset.Add(48*time.Hour)) {
				t.Fatalf("partial %#v", partial)
			}
			if !strings.Contains(body, `"name":"uncapped"`) || !strings.Contains(body, `"remaining":null`) {
				t.Fatalf("unknown json %s", body)
			}
			if !strings.Contains(body, `"name":"empty"`) || !strings.Contains(body, `"remaining":0`) {
				t.Fatalf("exhausted json %s", body)
			}
		})
	}
}

func TestSafeDotDotIDs(t *testing.T) {
	db, home := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p-id", RepoPath: home}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-id", Project: "p-id", Title: "ids",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c..1", Objective: "o-id", Title: "card-dotdot-title", Kind: model.KindDev, Status: model.CardReady,
	}))
	must(t, db.CreateAttempt(ctx, &model.Attempt{
		ID: "a..1", Card: "c..1", Index: 0, Outcome: model.OutcomePassed,
	}))
	dir := filepath.Join(home, "attempts", "a..1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte("LOG_DOTDOT_OK"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "output.log"), []byte("OUTSIDE_SECRET_HOME"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "attempts", "output.log"), []byte("OUTSIDE_SECRET_ATTEMPTS"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/cards/c..1", "/api/cards/c..1"} {
		rec := doRaw(t, path)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "card-dotdot-title") {
			t.Fatalf("%s status %d body %s", path, rec.Code, rec.Body.String())
		}
	}
	logRec := doRaw(t, "/attempts/a..1/output.log")
	if logRec.Code != http.StatusOK || logRec.Body.String() != "LOG_DOTDOT_OK" {
		t.Fatalf("log status %d body %q", logRec.Code, logRec.Body.String())
	}

	bad := []string{
		"/cards/", "/cards/.", "/cards/..", "/cards/a/b", "/cards/a\\b",
		"/api/cards/", "/api/cards/.", "/api/cards/..", "/api/cards/a/b", "/api/cards/a\\b",
		"/attempts//output.log", "/attempts/./output.log", "/attempts/../output.log",
		"/attempts/a/b/output.log", "/attempts/a\\b/output.log",
	}
	for _, path := range bad {
		t.Run(path, func(t *testing.T) {
			rec := doRaw(t, path)
			body := rec.Body.String()
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status %d body %s", rec.Code, body)
			}
			for _, secret := range []string{"LOG_DOTDOT_OK", "OUTSIDE_SECRET_HOME", "OUTSIDE_SECRET_ATTEMPTS", "card-dotdot-title"} {
				if strings.Contains(body, secret) {
					t.Fatalf("leaked %s from %s", secret, path)
				}
			}
		})
	}
}

func TestCyclicDesignParentsStayOnBoard(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p-cycle", RepoPath: t.TempDir()}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-cycle", Project: "p-cycle", Title: "cyclic parents",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	links := []struct {
		id     string
		parent string
	}{
		{id: "aa-loop-kid", parent: "loop-d"},
		{id: "aa-pair-kid", parent: "pair-a"},
		{id: "chain-h", parent: ""},
		{id: "chain-i", parent: "chain-h"},
		{id: "chain-j", parent: "chain-i"},
		{id: "loop-c", parent: "loop-e"},
		{id: "loop-d", parent: "loop-c"},
		{id: "loop-e", parent: "loop-d"},
		{id: "pair-a", parent: "pair-b"},
		{id: "pair-b", parent: "pair-a"},
		{id: "self-g", parent: "self-g"},
	}
	stored := map[string]string{}
	for _, link := range links {
		stored[link.id] = link.parent
		must(t, db.CreateNode(ctx, &model.DesignNode{
			ID: link.id, Objective: "o-cycle", Parent: link.parent,
			Layer: model.LayerModule, Status: model.NodeDrafting,
		}))
	}

	for _, path := range []string{"/", "/api/work"} {
		t.Run(path, func(t *testing.T) {
			rec := do(t, http.MethodGet, path)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if strings.Contains(body, "Internal Server Error") || strings.Contains(body, "invalid character") {
				t.Fatalf("board failed: %s", body)
			}
			if path == "/" {
				for _, link := range links {
					marker := "node " + link.id + " "
					if strings.Count(body, marker) != 1 {
						t.Fatalf("%s appears %d times", link.id, strings.Count(body, marker))
					}
					row := "node " + link.id + " status drafting open_questions 0 parent " + link.parent + " layer module"
					if !strings.Contains(body, row) {
						t.Fatalf("missing stored parent row %q", row)
					}
				}
				assertDesignDisplay(t, stored, htmlDesignDisplay(t, body, "o-cycle"))
				return
			}
			view := decode[currentView](t, rec)
			if len(view.Objectives) != 1 || view.Objectives[0].ID != "o-cycle" {
				t.Fatalf("objectives %#v", view.Objectives)
			}
			seen, display, cyclic := indexDesignForest(view.Objectives[0].Nodes)
			if cyclic {
				t.Fatal("display forest contains a cycle")
			}
			if len(seen) != len(links) {
				t.Fatalf("saw %d nodes, stored %d", len(seen), len(links))
			}
			for _, link := range links {
				got, ok := seen[link.id]
				if !ok || got != 1 {
					t.Fatalf("%s appearances %d", link.id, got)
				}
				if parent := displayParentField(view.Objectives[0].Nodes, link.id); parent != link.parent {
					t.Fatalf("%s parent %q, stored %q", link.id, parent, link.parent)
				}
			}
			assertDesignDisplay(t, stored, display)
		})
	}
}

func TestMalformedAttemptEventKeepsCardDetail(t *testing.T) {
	db, _ := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p-ev-soft", RepoPath: t.TempDir()}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-ev-soft", Project: "p-ev-soft", Title: "soft events",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-soft", Objective: "o-ev-soft", Title: "soft event card",
		Kind: model.KindDev, Status: model.CardRunning,
	}))
	must(t, db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-soft", Card: "c-soft", Index: 0,
		Outcome: model.OutcomeTestsFailed, ErrorExcerpt: "soft-excerpt",
		Exit: intPtr(17), BaseCommit: "base-event-f1", HeadCommit: "head-event-f1",
	}))
	events := []struct {
		id   string
		typ  string
		data string
		kind string
	}{
		{id: "e-obj", typ: "object", data: `{"ok-token":1}`, kind: "valid"},
		{id: "e-arr", typ: "array", data: `["arr-token",2]`, kind: "valid"},
		{id: "e-num", typ: "number", data: `424242`, kind: "valid"},
		{id: "e-null", typ: "null", data: `null`, kind: "valid"},
		{id: "e-str", typ: "json-string", data: `"json-string-token"`, kind: "valid"},
		{id: "e-plain", typ: "plain", data: `plain-event-text`, kind: "invalid"},
		{id: "e-cut", typ: "truncated", data: `{"truncated-json":`, kind: "invalid"},
		{id: "e-empty", typ: "empty", data: ``, kind: "empty"},
	}
	for _, ev := range events {
		must(t, db.AppendEvent(ctx, &model.Event{
			ID: ev.id, Entity: "attempt:a-soft", Type: ev.typ, Data: json.RawMessage(ev.data),
		}))
	}

	for _, path := range []string{"/cards/c-soft", "/api/cards/c-soft"} {
		t.Run(path, func(t *testing.T) {
			rec := do(t, http.MethodGet, path)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if strings.Contains(body, "Internal Server Error") || strings.Contains(body, "invalid character") {
				t.Fatalf("card detail failed: %s", body)
			}
			if path == "/cards/c-soft" {
				section := attemptSection(t, body, "a-soft")
				assertContains(t, section,
					"outcome tests_failed", "excerpt soft-excerpt", "exit 17",
					"base base-event-f1", "head head-event-f1",
					"plain-event-text", "truncated-json",
					"ok-token", "arr-token", "424242", "json-string-token", "event null", "event empty",
				)
				return
			}
			var raw any
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}
			card := decode[cardView](t, rec)
			if len(card.Attempts) != 1 {
				t.Fatalf("attempts %#v", card.Attempts)
			}
			attempt := card.Attempts[0]
			if attempt.ID != "a-soft" || attempt.Outcome != "tests_failed" || attempt.ErrorExcerpt != "soft-excerpt" {
				t.Fatalf("attempt %#v", attempt)
			}
			if attempt.Exit == nil || *attempt.Exit != 17 || attempt.BaseCommit != "base-event-f1" || attempt.HeadCommit != "head-event-f1" {
				t.Fatalf("evidence %#v", attempt)
			}
			if len(attempt.Events) != len(events) {
				t.Fatalf("events %d", len(attempt.Events))
			}
			for _, ev := range events {
				got := eventByType(attempt.Events, ev.typ)
				if got.Type != ev.typ {
					t.Fatalf("missing event %s in %#v", ev.typ, attempt.Events)
				}
				assertEventPayload(t, got.Data, ev.data, ev.kind)
			}
		})
	}
}

func seedCurrent(t *testing.T) (*store.Store, string) {
	t.Helper()
	db, home := openHome(t)
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-live", Project: "p1", Title: "xss <script>alert(1)</script>",
		Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-paused", Project: "p1", Title: "paused objective hidden",
		Status: model.ObjectivePaused, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-done", Project: "p1", Title: "done objective",
		Status: model.ObjectiveDone, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-canceled", Project: "p1", Title: "canceled objective",
		Status: model.ObjectiveCanceled, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o-cand", Project: "p1", Title: "candidate objective",
		Status: model.ObjectiveDoneCandidate, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateNode(ctx, &model.DesignNode{
		ID: "n-mod", Objective: "o-live", Layer: model.LayerModule, Status: model.NodeFrozen,
		OpenQuestions: model.OpenQuestionList{
			{Text: "settled fact", Type: model.OQFact, Status: model.OQAnswered},
			{Text: "still open", Type: model.OQFact, Status: model.OQOpen},
			{Text: "gone stale", Type: model.OQFact, Status: model.OQStale},
		},
	}))
	must(t, db.CreateNode(ctx, &model.DesignNode{
		ID: "n-dir", Objective: "o-live", Layer: model.LayerDirection, Status: model.NodeDrafting,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-ready", Objective: "o-live", Title: "ready card", Kind: model.KindDev, Status: model.CardReady,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-wait", Objective: "o-live", Title: "waiting card", Kind: model.KindDev, Status: model.CardWaiting,
		WaitReason: "blocked by c-merge on calc.go Answer",
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-run", Objective: "o-live", Title: "running card", Kind: model.KindDev, Status: model.CardRunning,
		Claims: []model.Claim{{Path: "calc.go", Symbol: "Answer"}},
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-merge", Objective: "o-live", Title: "queue me", Kind: model.KindDev, Status: model.CardMergeQueued,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-paused", Objective: "o-live", Title: "paused card", Kind: model.KindDev, Status: model.CardPaused,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-held", Objective: "o-live", Title: "held card", Kind: model.KindDev, Status: model.CardPaused,
		Legacy: model.Legacy{Status: "held", Reason: "operator hold"},
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-v1", Objective: "o-live", Title: "zebra-token imported", Kind: model.KindDev, Status: model.CardReady,
		Legacy: model.Legacy{Status: "queued", SourcePath: "v1/queue/c-v1"},
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: "c-on-paused", Objective: "o-paused", Title: "card on paused objective", Kind: model.KindDev, Status: model.CardReady,
	}))
	reason := model.RouteReason{
		Candidates: []model.RouteCandidate{{Channel: "ch-main", Model: "fake", Remaining: 0.5}},
		Filtered:   []model.FilteredCandidate{{Channel: "ch-other", Model: "slow", Reason: "filtered-because-redline"}},
		Scores:     []model.RouteScore{{Channel: "ch-main", Model: "fake", Score: 1.5}},
	}
	must(t, db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-run", Card: "c-run", Index: 0,
		Route:       model.Route{Channel: "ch-main", Model: "fake"},
		RouteReason: reason,
		StartedAt:   time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC),
	}))
	must(t, db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-end", Card: "c-run", Index: 1,
		Route:        model.Route{Channel: "ch-main", Model: "fake"},
		RouteReason:  reason,
		StartedAt:    time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC),
		EndedAt:      time.Date(2026, 10, 31, 2, 0, 0, 0, time.UTC),
		Outcome:      model.OutcomeTestsFailed,
		ErrorClass:   model.ErrorTestsFailed,
		ErrorExcerpt: "boom-excerpt",
	}))
	now := time.Now().UTC().Truncate(time.Second)
	must(t, db.CreateChannel(ctx, &model.Channel{
		ID: "ch-main", Runner: model.RunnerFake, Family: "fake", Tier: model.TierT2, Health: model.HealthDegraded,
		Concurrency: 4, Redline: 0.25,
		QuotaWindows: []model.QuotaWindow{
			{Name: "5h", LimitTokens: 1000, Remaining: 0.5, Confidence: 1, ResetAt: now.Add(5 * time.Hour)},
			{Name: "weekly", LimitTokens: 1000, Remaining: 0.25, Confidence: 0.5, ResetAt: now.Add(7 * 24 * time.Hour)},
		},
	}))
	must(t, db.CreateChannel(ctx, &model.Channel{
		ID: "ch-idle", Runner: model.RunnerFake, Family: "fake", Tier: model.TierT1, Health: model.HealthOK,
		Concurrency: 2, Redline: 0.5,
		QuotaWindows: []model.QuotaWindow{
			{Name: "daily", LimitRequests: 10, Remaining: 1, Confidence: 1, ResetAt: now.Add(24 * time.Hour)},
		},
	}))
	must(t, db.CreateQuestion(ctx, &model.Question{
		ID: "q-open", Objective: "o-live", Kind: model.QuestionFreeze, Text: "freeze the direction?",
	}))
	must(t, db.CreateQuestion(ctx, &model.Question{
		ID: "q-done", Objective: "o-live", Kind: model.QuestionCustom, Text: "already settled question", Answer: "yes",
	}))
	must(t, db.CreateQuestion(ctx, &model.Question{
		ID: "q-hist", Objective: "o-done", Kind: model.QuestionDone, Text: "close the old objective",
	}))
	writeLog(t, home, "a-end")
	return db, home
}

func seedCard(t *testing.T, home, cardID string) {
	t.Helper()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	must(t, db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: home}))
	must(t, db.CreateObjective(ctx, &model.Objective{
		ID: "o", Project: "p", Title: cardID, Status: model.ObjectiveActive,
		Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	must(t, db.CreateCard(ctx, &model.Card{
		ID: cardID, Objective: "o", Title: cardID, Kind: model.KindDev, Status: model.CardReady,
	}))
}

func openHome(t *testing.T) (*store.Store, string) {
	t.Helper()
	home := t.TempDir()
	t.Cleanup(CloseDB)
	t.Setenv("CARDEX_HOME", home)
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, home
}

func writeLog(t *testing.T, home, attemptID string) {
	t.Helper()
	dir := filepath.Join(home, "attempts", attemptID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("MARKER_EARLY_NOT_IN_TAIL\n")
	b.WriteString(strings.Repeat("x", 80*1024))
	b.WriteString("\nMARKER_END_PRESENT\n")
	if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

type stored struct {
	Projects   []model.Project
	Objectives []model.Objective
	Nodes      []model.DesignNode
	Cards      []model.Card
	Attempts   []model.Attempt
	Channels   []model.Channel
	Questions  []model.Question
}

func snapshot(t *testing.T, db *store.Store) stored {
	t.Helper()
	ctx := context.Background()
	var s stored
	var err error
	if s.Projects, err = db.ListProjects(ctx); err != nil {
		t.Fatal(err)
	}
	if s.Objectives, err = db.ListObjectives(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s.Nodes, err = db.ListNodes(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s.Cards, err = db.ListCards(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s.Attempts, err = db.ListAttempts(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s.Channels, err = db.ListChannels(ctx); err != nil {
		t.Fatal(err)
	}
	if s.Questions, err = db.ListQuestions(ctx, ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func do(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func doRaw(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://board.test/", nil)
	req.URL.Path = path
	Handler().ServeHTTP(rec, req)
	return rec
}

func intPtr(n int) *int {
	v := n
	return &v
}

func htmlNested(html, parent, child string) bool {
	p := strings.Index(html, "node "+parent+" ")
	c := strings.Index(html, "node "+child+" ")
	if p < 0 || c < 0 || c < p {
		return false
	}
	between := html[p:c]
	return !strings.Contains(between, "</li>") && strings.Contains(between, "<ul>")
}

func assertNested(t *testing.T, html, parent, child string) {
	t.Helper()
	if htmlNested(html, parent, child) {
		return
	}
	p := strings.Index(html, "node "+parent+" ")
	c := strings.Index(html, "node "+child+" ")
	t.Fatalf("expected %s inside %s; parent=%d child=%d", child, parent, p, c)
}

func htmlDesignDisplay(t *testing.T, body, objectiveID string) map[string]string {
	t.Helper()
	start := strings.Index(body, "objective "+objectiveID+" ")
	if start < 0 {
		t.Fatalf("missing objective %s", objectiveID)
	}
	section := body[start:]
	end := strings.Index(section, "</article>")
	if end < 0 {
		t.Fatal("objective article did not finish")
	}
	section = section[:end]
	display := map[string]string{}
	var stack []string
	for {
		nodeRel := strings.Index(section, "node ")
		closeRel := strings.Index(section, "</li>")
		if nodeRel < 0 && closeRel < 0 {
			break
		}
		if nodeRel >= 0 && (closeRel < 0 || nodeRel < closeRel) {
			id := section[nodeRel+len("node "):]
			sp := strings.IndexByte(id, ' ')
			if sp < 0 {
				t.Fatalf("malformed design row %q", id)
			}
			id = id[:sp]
			parent := ""
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			if _, ok := display[id]; ok {
				t.Fatalf("duplicate html node %s", id)
			}
			display[id] = parent
			stack = append(stack, id)
			section = section[nodeRel+len("node ")+len(id):]
			continue
		}
		if len(stack) == 0 {
			t.Fatalf("html closed a design node that was not open: %q", section[:min(80, len(section))])
		}
		stack = stack[:len(stack)-1]
		section = section[closeRel+len("</li>"):]
	}
	if len(stack) != 0 {
		t.Fatalf("unclosed design nodes %v", stack)
	}
	return display
}

func assertDesignDisplay(t *testing.T, stored, display map[string]string) {
	t.Helper()
	if len(display) != len(stored) {
		t.Fatalf("display nodes %d, stored %d (%#v)", len(display), len(stored), display)
	}
	for id := range stored {
		if _, ok := display[id]; !ok {
			t.Fatalf("display missing %s", id)
		}
	}
	if display["chain-h"] != "" || display["chain-i"] != "chain-h" || display["chain-j"] != "chain-i" {
		t.Fatalf("chain display %#v", display)
	}
	if display["aa-pair-kid"] != "pair-a" || display["aa-loop-kid"] != "loop-d" {
		t.Fatalf("descendant display %#v", display)
	}
	if display["self-g"] != "" {
		t.Fatalf("self-parent display parent %q", display["self-g"])
	}
	assertOneDisplayBackEdge(t, []string{"pair-a", "pair-b"}, stored, display)
	assertOneDisplayBackEdge(t, []string{"loop-c", "loop-d", "loop-e"}, stored, display)
}

func indexDesignForest(nodes []nodeView) (map[string]int, map[string]string, bool) {
	seen := map[string]int{}
	display := map[string]string{}
	cyclic := false
	var walk func(nodeView, string, map[string]bool)
	walk = func(n nodeView, parent string, stack map[string]bool) {
		seen[n.ID]++
		display[n.ID] = parent
		if stack[n.ID] {
			cyclic = true
			return
		}
		stack[n.ID] = true
		for _, child := range n.Children {
			walk(child, n.ID, stack)
		}
		delete(stack, n.ID)
	}
	stack := map[string]bool{}
	for _, n := range nodes {
		walk(n, "", stack)
	}
	return seen, display, cyclic
}

func displayParentField(nodes []nodeView, id string) string {
	n := nodeByID(nodes, id)
	return n.Parent
}

func assertOneDisplayBackEdge(t *testing.T, cycle []string, stored, display map[string]string) {
	t.Helper()
	missing := 0
	for _, id := range cycle {
		if display[id] == stored[id] {
			continue
		}
		missing++
		if display[id] != "" {
			t.Fatalf("%s display parent %q, stored %q", id, display[id], stored[id])
		}
	}
	if missing != 1 {
		t.Fatalf("cycle %v omitted %d display edges", cycle, missing)
	}
}

func assertEventPayload(t *testing.T, got json.RawMessage, stored, kind string) {
	t.Helper()
	var have any
	if err := json.Unmarshal(got, &have); err != nil {
		t.Fatalf("%s data %q: %v", kind, got, err)
	}
	switch kind {
	case "empty":
		obj, ok := have.(map[string]any)
		if !ok || len(obj) != 0 {
			t.Fatalf("empty data %#v raw %s", have, got)
		}
	case "valid":
		var want any
		if err := json.Unmarshal([]byte(stored), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(want, have) {
			t.Fatalf("valid data got %#v (%s) want %#v", have, got, want)
		}
	case "invalid":
		text, ok := have.(string)
		if !ok || text != stored {
			t.Fatalf("invalid data %#v raw %s want %q", have, got, stored)
		}
	default:
		t.Fatalf("unknown payload kind %s", kind)
	}
}

func eventByType(events []eventView, typ string) eventView {
	for _, ev := range events {
		if ev.Type == typ {
			return ev
		}
	}
	return eventView{}
}

func attemptSection(t *testing.T, body, id string) string {
	t.Helper()
	marker := "attempt " + id
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("missing %s", marker)
	}
	rest := body[i:]
	j := strings.Index(rest, "</li>")
	if j < 0 {
		t.Fatalf("missing end of %s", id)
	}
	return rest[:j]
}

func windowLine(t *testing.T, body, name string) string {
	t.Helper()
	marker := "window " + name + " "
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, marker) {
			return line
		}
	}
	t.Fatalf("missing %s", marker)
	return ""
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// assertPollerReloads checks the inline script reloads the HTML document.
// A fetch that ignores its response leaves the server-rendered page stale.
func assertPollerReloads(t *testing.T, body string) {
	t.Helper()
	start := strings.Index(body, "<script>")
	end := strings.Index(body, "</script>")
	if start < 0 || end < start {
		t.Fatal("missing inline poller")
	}
	script := body[start:end]
	if !strings.Contains(script, "setInterval") || !strings.Contains(script, "location.reload()") {
		t.Fatalf("poller does not reload the visible document: %s", script)
	}
	if strings.Contains(script, "fetch(") {
		t.Fatalf("poller fetches without applying the response: %s", script)
	}
}

func assertContains(t *testing.T, body string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(body, part) {
			t.Fatalf("body missing %q", part)
		}
	}
}

func nodeByID(nodes []nodeView, id string) nodeView {
	for _, n := range nodes {
		if n.ID == id {
			return n
		}
		if child := nodeByID(n.Children, id); child.ID == id {
			return child
		}
	}
	return nodeView{}
}

func countOf(counts []statusCount, status string) int {
	for _, c := range counts {
		if c.Status == status {
			return c.Count
		}
	}
	return -1
}

func channelByID(channels []channelView, id string) channelView {
	for _, ch := range channels {
		if ch.ID == id {
			return ch
		}
	}
	return channelView{}
}

func attemptByID(attempts []attemptView, id string) attemptView {
	for _, a := range attempts {
		if a.ID == id {
			return a
		}
	}
	return attemptView{}
}

func itemIDs(items []historyItem) map[string]bool {
	out := map[string]bool{}
	for _, item := range items {
		out[item.ID] = true
	}
	return out
}

func pageID(i int) string {
	return "page-" + leftPad(i, 3)
}

func bulkID(i int) string {
	return "bulk-" + leftPad(i, 5)
}

func leftPad(n, width int) string {
	s := ""
	for i := 0; i < width; i++ {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}
