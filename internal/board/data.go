package board

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/apiusage"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

const historyPageSize = 50

type pageData struct {
	Title    string
	View     string
	Current  *currentView
	Channels *channelsView
	Card     *cardView
	History  *historyView
}

type currentView struct {
	Objectives       []objectiveView   `json:"objectives"`
	Cards            []cardBrief       `json:"cards"`
	StatusCounts     []statusCount     `json:"status_counts"`
	Waiting          []waitingCard     `json:"waiting"`
	RunningAttempts  []runningAttempt  `json:"running_attempts"`
	MergeQueue       []cardBrief       `json:"merge_queue"`
	PendingQuestions []questionBrief   `json:"pending_questions"`
	Progress         []projectProgress `json:"progress"`
	Groups           []groupCount      `json:"groups"`
	// StatusFolders and ProjectFolders are the two server-rendered boards.
	// They are HTML-only; /api/work stays the machine view.
	StatusFolders  []folderColumn `json:"-"`
	ProjectFolders []folderColumn `json:"-"`
	// BoardView is status or project, from ?view=. Empty means status.
	BoardView string `json:"-"`
	// ViewChosen is true when the request named ?view=status or ?view=project.
	// Those links are the no-JS view switch, so the response opens the board
	// pane instead of the overview.
	ViewChosen bool `json:"-"`
	// Inbox is PendingQuestions minus ones the scheduler no longer delivers
	// (canceled card, or a no-output question on a card that finished since)
	// and, by default, minus questions on paused objectives or paused cards.
	Inbox  []questionBrief `json:"inbox"`
	Lanes  []runningLane   `json:"lanes"`
	Models []modelActivity `json:"models"`
	// PausedQuestionCount is unanswered Inbox-eligible questions that belong
	// to a paused objective or a paused card. Default Inbox omits them.
	PausedQuestionCount int `json:"paused_question_count"`
	// IncludePaused is true when the request asked to list paused questions
	// in Inbox. HTML-only; JSON still reports paused_question_count.
	IncludePaused bool `json:"-"`
}

type objectiveView struct {
	ID      string     `json:"id"`
	Title   string     `json:"title"`
	Status  string     `json:"status"`
	Project string     `json:"project"`
	Nodes   []nodeView `json:"nodes"`
	Cards   []cardRow  `json:"cards"`
}

// cardRow is one current card under its objective on the details tab.
type cardRow struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Group      string `json:"group"`
	WaitReason string `json:"wait_reason,omitempty"`
}

// groupCount is how many current cards fall in one status group.
type groupCount struct {
	Group string `json:"group"`
	Label string `json:"label"`
	Tone  string `json:"tone"`
	Count int    `json:"count"`
}

// folderColumn is one open folder on the board. Status folders set Group;
// project folders set Objective and leave Group empty.
type folderColumn struct {
	Class     string
	Group     string
	Name      string
	Desc      string
	DescFull  string
	Cards     []cardRow
	Objective objectiveView
}

type nodeView struct {
	ID                string     `json:"id"`
	Parent            string     `json:"parent"`
	Layer             string     `json:"layer"`
	Status            string     `json:"status"`
	OpenQuestionCount int        `json:"open_question_count"`
	Children          []nodeView `json:"children"`
}

type statusCount struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

type waitingCard struct {
	ID         string `json:"id"`
	WaitReason string `json:"wait_reason"`
}

type runningAttempt struct {
	ID      string      `json:"id"`
	Card    string      `json:"card"`
	Channel string      `json:"channel"`
	Claims  []claimView `json:"claims"`
}

type claimView struct {
	Path   string `json:"path"`
	Symbol string `json:"symbol"`
}

type cardBrief struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status,omitempty"`
}

type questionBrief struct {
	ID             string   `json:"id"`
	Objective      string   `json:"objective"`
	Text           string   `json:"text"`
	Human          string   `json:"human"`
	Options        []string `json:"options"`
	Scope          string   `json:"scope"`
	ScopeKind      string   `json:"scope_kind"`
	ScopeTitle     string   `json:"scope_title"`
	ObjectiveTitle string   `json:"objective_title"`
	Project        string   `json:"project"`
}

type channelsView struct {
	Ranking        *rankingView    `json:"ranking,omitempty"`
	Channels       []channelView   `json:"channels"`
	Models         []modelActivity `json:"models"`
	ActiveModels   int             `json:"active_models"`
	ActiveChannels int             `json:"active_channels"`
	Running        int             `json:"running"`
	Tab            string          `json:"tab"`
	TierConvention string          `json:"tier_convention"`
}

type channelView struct {
	ID           string            `json:"id"`
	Runner       string            `json:"runner"`
	SourceGroup  string            `json:"source_group"`
	Tier         string            `json:"tier"`
	Models       []string          `json:"models"`
	Health       string            `json:"health"`
	Redline      float64           `json:"redline"`
	Concurrency  int               `json:"concurrency"`
	Occupied     int               `json:"occupied"`
	Windows      []windowView      `json:"windows"`
	Subscription *subscriptionView `json:"subscription,omitempty"`
	Mapping      string            `json:"subscription_mapping,omitempty"`
	HeldUntil    string            `json:"subscription_held_until,omitempty"`
	HoldReason   string            `json:"subscription_hold_reason,omitempty"`
}

type subscriptionView struct {
	Provider   string                   `json:"provider"`
	Source     string                   `json:"source"`
	CapturedAt string                   `json:"captured_at"`
	State      string                   `json:"state"`
	Windows    []subscriptionWindowView `json:"windows"`
	Credits    *float64                 `json:"credits,omitempty"`
	CreditsAt  string                   `json:"credits_at,omitempty"`
}

type subscriptionWindowView struct {
	Name      string   `json:"name"`
	Remaining *float64 `json:"remaining"`
	ResetAt   string   `json:"reset_at"`
}

func (w subscriptionWindowView) PercentLabel() string {
	return (windowView{CurrentRemaining: w.Remaining}).PercentLabel()
}

func (s subscriptionView) StateLabel() string {
	switch s.State {
	case "known":
		return "有效快照"
	case "stale":
		return "unknown（快照过期）"
	case "unsupported_source":
		return "unknown（来源未支持）"
	case "read_failed":
		return "unknown（快照不可读）"
	default:
		return "unknown（缺少有效用量）"
	}
}

func (s subscriptionView) CreditsLabel() string {
	if s.Credits == nil {
		return "unknown"
	}
	return strconv.FormatFloat(*s.Credits, 'f', -1, 64) + " credits"
}

func loadSubscriptions(home string, view *channelsView, channels []model.Channel) {
	now := time.Now()
	cfg := loop.LoadConfig(home).SubscriptionRouting
	status := quota.SubscriptionStatuses(home, channels, now, cfg.MaxAge, cfg.DefaultRedline)
	for i := range view.Channels {
		ch := &view.Channels[i]
		s, err := quota.ReadSubscriptionWithAge(home, ch.SourceGroup, ch.ID, now, cfg.MaxAge)
		if s != nil || err != nil || status[i].HasMappingOrHold {
			ch.Mapping = status[i].Mapping
		}
		if status[i].HoldUntil != nil {
			ch.HeldUntil = formatReset(*status[i].HoldUntil)
		}
		ch.HoldReason = status[i].HoldReason
		if err != nil {
			ch.Subscription = &subscriptionView{State: "read_failed"}
			continue
		}
		if s == nil {
			continue
		}
		v := &subscriptionView{
			Provider: s.Provider, Source: s.Source, CapturedAt: formatReset(s.CapturedAt),
			State: s.State, Credits: s.Credits, CreditsAt: formatReset(s.CreditsAt),
			Windows: []subscriptionWindowView{},
		}
		for _, w := range s.Windows {
			v.Windows = append(v.Windows, subscriptionWindowView{Name: w.Name, Remaining: w.Remaining, ResetAt: formatReset(w.ResetAt)})
		}
		ch.Subscription = v
	}
}

type windowView struct {
	Name             string   `json:"name"`
	Remaining        *float64 `json:"remaining"`
	Confidence       float64  `json:"confidence"`
	ResetAt          string   `json:"reset_at"`
	CurrentRemaining *float64 `json:"current_remaining"`
}

type modelActivity struct {
	Name     string        `json:"name"`
	Channels []string      `json:"channels"`
	Tasks    []runningLane `json:"tasks"`
}

func buildModelActivity(channels []model.Channel, lanes []runningLane) []modelActivity {
	byModel := map[string]*modelActivity{}
	add := func(name, channel string) *modelActivity {
		if name == "" {
			name = "未知模型"
		}
		m := byModel[name]
		if m == nil {
			m = &modelActivity{Name: name, Channels: []string{}, Tasks: []runningLane{}}
			byModel[name] = m
		}
		if channel != "" && !slices.Contains(m.Channels, channel) {
			m.Channels = append(m.Channels, channel)
		}
		return m
	}
	for _, ch := range channels {
		for _, name := range ch.Models {
			add(name, ch.ID)
		}
	}
	for _, lane := range lanes {
		m := add(lane.Model, lane.Channel)
		m.Tasks = append(m.Tasks, lane)
	}
	out := make([]modelActivity, 0, len(byModel))
	for _, m := range byModel {
		sort.Strings(m.Channels)
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Tasks) != len(out[j].Tasks) {
			return len(out[i].Tasks) > len(out[j].Tasks)
		}
		return out[i].Name < out[j].Name
	})
	return out
}

type cardView struct {
	ID             string               `json:"id"`
	Title          string               `json:"title"`
	Status         string               `json:"status"`
	Objective      string               `json:"objective"`
	ObjectiveTitle string               `json:"objective_title"`
	Project        string               `json:"project"`
	Body           string               `json:"body"`
	WaitReason     string               `json:"wait_reason"`
	ReworkNote     string               `json:"rework_note"`
	Questions      []questionBrief      `json:"questions"`
	Attempts       []attemptView        `json:"attempts"`
	History        []historyEvent       `json:"history"`
	ReviewProgress store.ReviewProgress `json:"review_progress"`
}

type historyEvent struct {
	TS   string          `json:"ts"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type eventView struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

type attemptView struct {
	ID            string            `json:"id"`
	RouteReason   model.RouteReason `json:"route_reason"`
	Outcome       string            `json:"outcome"`
	ErrorExcerpt  string            `json:"error_excerpt"`
	Exit          *int              `json:"exit"`
	BaseCommit    string            `json:"base_commit"`
	HeadCommit    string            `json:"head_commit"`
	Events        []eventView       `json:"events"`
	LogTailURL    string            `json:"log_tail_url"`
	Ended         bool              `json:"ended"`
	Evidence      []string          `json:"evidence"`
	APIMetering   *apiusage.View    `json:"api_metering,omitempty"`
	RequestedTier string            `json:"requested_tier,omitempty"`
	ActualTier    string            `json:"actual_tier,omitempty"`
	BorrowReason  string            `json:"borrow_reason,omitempty"`
	TierLabel     string            `json:"tier_label,omitempty"`
}

func attemptTierLabel(r model.RouteReason, selected model.Route) (req, actual, borrow, label string) {
	req = string(r.RequestedTier)
	actual = string(r.ActualTier)
	if actual == "" {
		if t := r.SelectedTier(selected); t != model.TierNone {
			actual = string(t)
		}
	}
	borrow = r.BorrowReason
	if req != "" && actual != "" && req != actual {
		if borrow != "" {
			label = req + "→" + actual + " (" + borrow + ")"
		} else {
			label = req + "→" + actual
		}
		return req, actual, borrow, label
	}
	if actual != "" {
		label = actual
	} else if req != "" {
		label = req
	}
	return req, actual, borrow, label
}

// RouteReasonJSON is the route reason as HTML-escaped text in the card template.
func (a attemptView) RouteReasonJSON() string {
	b, err := json.Marshal(a.RouteReason)
	if err != nil {
		return ""
	}
	return string(b)
}

func (a attemptView) APIMeteringJSON() string {
	if a.APIMetering == nil {
		return ""
	}
	b, err := json.MarshalIndent(a.APIMetering, "", "  ")
	if err != nil {
		return ""
	}
	return string(b)
}

type historyView struct {
	Query    string        `json:"query"`
	Status   string        `json:"status"`
	Page     int           `json:"page"`
	PageSize int           `json:"page_size"`
	Total    int           `json:"total"`
	Items    []historyItem `json:"items"`
}

type historyItem struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	Title        string `json:"title"`
	Status       string `json:"status"`
	LegacyStatus string `json:"legacy_status,omitempty"`
	LegacySource string `json:"legacy_source,omitempty"`
	LegacyReason string `json:"legacy_reason,omitempty"`
}

// Href links a history card to its detail and an objective back to a history search.
func (h historyItem) Href() string {
	if h.Kind == "card" {
		return "/cards/" + url.PathEscape(h.ID)
	}
	return "/history?q=" + url.QueryEscape(h.ID)
}

// loadCurrent lists active objectives and their current cards. Cards of other
// objectives, including a large done/canceled history, are never loaded into
// this response. Unanswered questions are selected separately and stay when
// the objective is active, paused, or done_candidate. Default Inbox omits
// questions on paused objectives and paused cards.
func loadCurrent(ctx context.Context, db *store.Store) (*currentView, error) {
	return loadCurrentInbox(ctx, db, false)
}

func loadCurrentInbox(ctx context.Context, db *store.Store, includePaused bool) (*currentView, error) {
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		return nil, err
	}
	return loadCurrentInboxWithAttempts(ctx, db, includePaused, attempts)
}

func loadCurrentInboxWithAttempts(ctx context.Context, db *store.Store, includePaused bool, attempts []model.Attempt) (*currentView, error) {
	objectives, err := db.ListObjectives(ctx, "")
	if err != nil {
		return nil, err
	}
	questions, err := db.ListQuestions(ctx, "")
	if err != nil {
		return nil, err
	}
	view := &currentView{
		Objectives:       []objectiveView{},
		Cards:            []cardBrief{},
		Waiting:          []waitingCard{},
		RunningAttempts:  []runningAttempt{},
		MergeQueue:       []cardBrief{},
		PendingQuestions: []questionBrief{},
		Inbox:            []questionBrief{},
		IncludePaused:    includePaused,
	}
	counts := map[model.CardStatus]int{}
	var inputs []progressInput
	openQ := map[string]int{}
	for _, q := range questions {
		if q.Answer == "" {
			openQ[q.Objective]++
		}
	}
	objStatus := map[string]model.ObjectiveStatus{}
	objByID := map[string]model.Objective{}
	cardsByID := map[string]model.Card{}
	for _, o := range objectives {
		objStatus[o.ID] = o.Status
		objByID[o.ID] = o
		if o.Status != model.ObjectiveActive {
			continue
		}
		nodes, err := db.ListNodes(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		flat := make([]nodeView, 0, len(nodes))
		for _, n := range nodes {
			flat = append(flat, nodeView{
				ID:                n.ID,
				Parent:            n.Parent,
				Layer:             string(n.Layer),
				Status:            string(n.Status),
				OpenQuestionCount: openQuestionCount(n),
			})
		}
		ov := objectiveView{ID: o.ID, Title: o.Title, Status: string(o.Status), Project: o.Project, Nodes: nestNodes(flat), Cards: []cardRow{}}
		cards, err := db.ListCards(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, progressInput{objective: o, cards: cards, nodes: nodes, questions: openQ[o.ID]})
		for _, c := range cards {
			if !currentCard(c) {
				continue
			}
			cardsByID[c.ID] = c
			counts[c.Status]++
			ov.Cards = append(ov.Cards, cardRow{ID: c.ID, Title: c.Title, Status: string(c.Status), Group: groupOf(string(c.Status)), WaitReason: c.WaitReason})
			view.Cards = append(view.Cards, cardBrief{ID: c.ID, Title: c.Title, Status: string(c.Status)})
			if c.Status == model.CardWaiting {
				view.Waiting = append(view.Waiting, waitingCard{ID: c.ID, WaitReason: c.WaitReason})
			}
			if c.Status == model.CardMergeQueued {
				view.MergeQueue = append(view.MergeQueue, cardBrief{ID: c.ID, Title: c.Title, Status: string(c.Status)})
			}
		}
		view.Objectives = append(view.Objectives, ov)
	}
	groupCounts := map[string]int{}
	for _, status := range model.AllCardStatuses() {
		view.StatusCounts = append(view.StatusCounts, statusCount{Status: string(status), Count: counts[status]})
		groupCounts[groupOf(string(status))] += counts[status]
	}
	for _, g := range groupOrder {
		view.Groups = append(view.Groups, groupCount{Group: g, Label: groupText[g], Tone: groupTone[g], Count: groupCounts[g]})
	}
	for _, a := range attempts {
		if !a.EndedAt.IsZero() {
			continue
		}
		card, ok := cardsByID[a.Card]
		if !ok {
			continue
		}
		run := runningAttempt{ID: a.ID, Card: a.Card, Channel: a.Route.Channel, Claims: []claimView{}}
		for _, cl := range card.Claims {
			run.Claims = append(run.Claims, claimView{Path: cl.Path, Symbol: cl.Symbol})
		}
		view.RunningAttempts = append(view.RunningAttempts, run)
	}
	var qCardIDs []string
	for _, q := range questions {
		if q.Answer == "" && pendingQuestionStatus(objStatus[q.Objective]) && q.ScopeKind == "card" && q.Scope != "" {
			qCardIDs = append(qCardIDs, q.Scope)
		}
	}
	cardScopes, err := db.ListQuestionCardScopes(ctx, qCardIDs)
	if err != nil {
		return nil, err
	}
	for _, q := range questions {
		if q.Answer != "" || !pendingQuestionStatus(objStatus[q.Objective]) {
			continue
		}
		b := briefQuestion(ctx, db, q, objByID, cardScopes)
		view.PendingQuestions = append(view.PendingQuestions, b)
		if staleQuestion(q, cardScopes) {
			continue
		}
		paused := pausedInboxQuestion(q, objStatus[q.Objective], cardScopes)
		if paused {
			view.PausedQuestionCount++
			if !includePaused {
				continue
			}
		}
		view.Inbox = append(view.Inbox, b)
	}
	view.Progress, view.Lanes = buildProgress(inputs, attempts, time.Now())
	view.Models = buildModelActivity(nil, view.Lanes)
	// Objectives with open cards first, then by project.
	sort.SliceStable(view.Objectives, func(i, j int) bool {
		oi, oj := openCards(view.Objectives[i]), openCards(view.Objectives[j])
		if (oi > 0) != (oj > 0) {
			return oi > 0
		}
		return view.Objectives[i].Project < view.Objectives[j].Project
	})
	view.StatusFolders, view.ProjectFolders = buildBoardFolders(view.Objectives)
	return view, nil
}

// buildBoardFolders groups current cards into status folders, in groupOrder,
// and one project folder per objective in display order. Empty status groups
// are omitted. Project paper is fnv1a32(objective ID) mod 7, skipping the
// left neighbour's colour.
func buildBoardFolders(objectives []objectiveView) (status []folderColumn, projects []folderColumn) {
	buckets := map[string][]cardRow{}
	for _, o := range objectives {
		for _, c := range o.Cards {
			g := folderGroup(c.Status)
			buckets[g] = append(buckets[g], c)
		}
	}
	status = []folderColumn{}
	for _, g := range folderOrder {
		cards := buckets[g]
		if len(cards) == 0 {
			continue
		}
		desc := groupDesc(g)
		status = append(status, folderColumn{
			Class:    groupClass[g],
			Group:    g,
			Name:     folderLabel[g],
			Desc:     desc,
			DescFull: desc,
			Cards:    cards,
		})
	}
	projects = []folderColumn{}
	prev := -1
	for _, o := range objectives {
		idx := paperFor(o.ID, prev)
		prev = idx
		short, full := objectiveBlurb(o.Title, o.ID)
		name := strings.TrimSpace(o.Title)
		if name == "" {
			name = o.ID
		}
		cards := o.Cards
		if cards == nil {
			cards = []cardRow{}
		}
		projects = append(projects, folderColumn{
			Class:     "g-pc-" + projectPaper[idx],
			Name:      name,
			Desc:      short,
			DescFull:  full,
			Cards:     cards,
			Objective: o,
		})
	}
	return status, projects
}

func openCards(o objectiveView) int {
	n := 0
	for _, c := range o.Cards {
		if c.Group != "done" && c.Group != "paused" {
			n++
		}
	}
	return n
}

// staleQuestion mirrors the scheduler's rule for questions it stops delivering.
func staleQuestion(q model.Question, scopes map[string]store.CardScope) bool {
	if q.ScopeKind != "card" || q.Scope == "" {
		return false
	}
	c, ok := scopes[q.Scope]
	if !ok {
		return false
	}
	switch c.Status {
	case model.CardCanceled:
		return true
	case model.CardDone, model.CardMerged:
		return strings.HasPrefix(q.Text, "no output after switching channel")
	}
	return false
}

// briefQuestion adds the plain-language reason and the titles a person needs
// to tell what the question is about.
func briefQuestion(ctx context.Context, db *store.Store, q model.Question, objs map[string]model.Objective, scopes map[string]store.CardScope) questionBrief {
	q = loop.PresentManualQuestion(ctx, db, q)
	b := questionBrief{ID: q.ID, Objective: q.Objective, Text: q.Text, Human: humanQuestion(q.Text),
		Options: q.Options, Scope: q.Scope, ScopeKind: q.ScopeKind}
	if b.Options == nil {
		b.Options = []string{}
	}
	if o, ok := objs[q.Objective]; ok {
		b.ObjectiveTitle, b.Project = o.Title, o.Project
	}
	if q.ScopeKind == "card" && q.Scope != "" {
		if c, ok := scopes[q.Scope]; ok {
			b.ScopeTitle = c.Title
		}
	}
	return b
}

// pendingQuestionStatus reports whether an unanswered question on an objective
// of this status stays on the default view. Kind is irrelevant. Paused and
// done_candidate are not active work; their unanswered questions still are.
func pendingQuestionStatus(status model.ObjectiveStatus) bool {
	switch status {
	case model.ObjectiveActive, model.ObjectivePaused, model.ObjectiveDoneCandidate:
		return true
	default:
		return false
	}
}

// pausedInboxQuestion reports whether an unanswered question belongs to a
// paused objective or a paused card. Those questions stay in PendingQuestions
// and are counted, but the default Inbox omits them.
func pausedInboxQuestion(q model.Question, status model.ObjectiveStatus, scopes map[string]store.CardScope) bool {
	if status == model.ObjectivePaused {
		return true
	}
	if q.ScopeKind != "card" || q.Scope == "" {
		return false
	}
	c, ok := scopes[q.Scope]
	if !ok {
		return false
	}
	return c.Status == model.CardPaused
}

func openQuestionCount(n model.DesignNode) int {
	nOpen := 0
	for _, q := range n.OpenQuestions {
		if q.Status != model.OQAnswered {
			nOpen++
		}
	}
	return nOpen
}

// currentCard is work on the default view. Paused cards, legacy held cards,
// and any v1 import (non-empty legacy status, source, or reason) are history.
func currentCard(c model.Card) bool {
	if c.Status == model.CardPaused {
		return false
	}
	if c.Legacy.Status == "held" {
		return false
	}
	return !legacyImported(c)
}

func legacyImported(c model.Card) bool {
	return c.Legacy.Status != "" || c.Legacy.SourcePath != "" || c.Legacy.Reason != ""
}

func loadChannels(ctx context.Context, db *store.Store, home string) (*channelsView, error) {
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		return nil, err
	}
	occupied := map[string]int{}
	for _, a := range attempts {
		// Align Occupied with PR 5 open-attempt semantics: only attempts with no
		// outcome, no exit code, and no ended_at occupy a channel slot.
		if a.Outcome == "" && a.Exit == nil && a.EndedAt.IsZero() && a.Route.Channel != "" {
			occupied[a.Route.Channel]++
		}
	}
	view := &channelsView{Channels: []channelView{}}
	current, err := loadCurrentInboxWithAttempts(ctx, db, false, attempts)
	if err != nil {
		return nil, err
	}
	view.Models = buildModelActivity(channels, current.Lanes)
	view.Running = len(current.Lanes)
	activeChannels := map[string]bool{}
	for _, m := range view.Models {
		if len(m.Tasks) > 0 {
			view.ActiveModels++
		}
		for _, task := range m.Tasks {
			if task.Channel != "" {
				activeChannels[task.Channel] = true
			}
		}
	}
	view.ActiveChannels = len(activeChannels)
	tierActive, err := db.TierConventionActive(ctx)
	if err != nil {
		return nil, err
	}
	view.TierConvention = "当前数据库尚未激活新版档位。"
	if tierActive {
		view.TierConvention = "当前数据库使用新编号：T1 最强，T2 常规，T3 较轻量。升级前的历史记录沿用原编号。"
	}
	now := time.Now()
	for _, ch := range channels {
		row := channelView{
			ID:          ch.ID,
			Runner:      string(ch.Runner),
			SourceGroup: ch.SourceGroup,
			Tier:        string(ch.Tier),
			Models:      ch.Models,
			Health:      string(ch.Health),
			Redline:     ch.Redline,
			Concurrency: ch.Concurrency,
			Occupied:    occupied[ch.ID],
			Windows:     []windowView{},
		}
		for _, w := range ch.QuotaWindows {
			row.Windows = append(row.Windows, windowView{
				Name:             w.Name,
				Remaining:        windowRemaining(w),
				Confidence:       w.Confidence,
				ResetAt:          formatReset(w.ResetAt),
				CurrentRemaining: localWindowRemaining(w, now),
			})
		}
		view.Channels = append(view.Channels, row)
	}
	loadSubscriptions(home, view, channels)
	return view, nil
}

func localWindowRemaining(w model.QuotaWindow, now time.Time) *float64 {
	if w.Confidence <= 0 || w.Confidence > 1 || math.IsNaN(w.Confidence) || math.IsNaN(w.Remaining) || math.IsInf(w.Remaining, 0) || w.Remaining < 0 || w.Remaining > 1 {
		return nil
	}
	if !w.ResetAt.IsZero() && !w.ResetAt.After(now) {
		return nil
	}
	return windowRemaining(w)
}

func (w windowView) PercentLabel() string {
	if w.CurrentRemaining == nil {
		return "unknown（未知）"
	}
	return strconv.FormatFloat(*w.CurrentRemaining*100, 'f', 0, 64) + "%"
}

func (c channelView) ReserveLabel() string {
	return strconv.FormatFloat(c.Redline*100, 'f', 0, 64) + "%"
}

func formatReset(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func loadCard(ctx context.Context, db *store.Store, id string) (view *cardView, err error) {
	err = db.WithTx(ctx, func(ctx context.Context) error {
		view, err = loadCardSnapshot(ctx, db, id)
		return err
	})
	return view, err
}

func loadCardSnapshot(ctx context.Context, db *store.Store, id string) (*cardView, error) {
	card, err := db.GetCard(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errNotFound
		}
		return nil, err
	}
	attempts, err := db.ListAttempts(ctx, id)
	if err != nil {
		return nil, err
	}
	history, err := cardHistory(ctx, db, card.ID)
	if err != nil {
		return nil, err
	}
	home, err := resolveHome()
	if err != nil {
		return nil, err
	}
	progress, err := db.ReviewProgress(ctx, card.ID)
	if err != nil {
		return nil, err
	}
	view := &cardView{
		ID: card.ID, Title: card.Title, Status: string(card.Status),
		Objective: card.Objective, Body: card.Body, WaitReason: card.WaitReason, ReworkNote: card.ReworkNote,
		Attempts: []attemptView{}, History: history, Questions: []questionBrief{}, ReviewProgress: progress,
	}
	objs := map[string]model.Objective{}
	if obj, err := db.GetObjective(ctx, card.Objective); err == nil {
		view.ObjectiveTitle, view.Project = obj.Title, obj.Project
		objs[obj.ID] = obj
	}
	if qs, err := db.ListQuestions(ctx, card.Objective); err == nil {
		scopes := map[string]store.CardScope{
			card.ID: {ID: card.ID, Title: card.Title, Status: card.Status},
		}
		for _, q := range qs {
			if q.Answer == "" && q.ScopeKind == "card" && q.Scope == card.ID {
				view.Questions = append(view.Questions, briefQuestion(ctx, db, q, objs, scopes))
			}
		}
	}
	for _, a := range attempts {
		events, err := db.ListEvents(ctx, "attempt:"+a.ID)
		if err != nil {
			return nil, err
		}
		evs := make([]eventView, 0, len(events))
		for _, e := range events {
			evs = append(evs, eventView{Type: e.Type, Data: eventData(e.Data)})
		}
		var metering *apiusage.View
		if e, meteringErr := db.GetAPIAttemptMetering(ctx, a); meteringErr == nil && e != nil {
			v := e.View()
			metering = &v
		}
		reqTier, actTier, borrowReason, tierLabel := attemptTierLabel(a.RouteReason, a.Route)
		view.Attempts = append(view.Attempts, attemptView{
			ID:            a.ID,
			APIMetering:   metering,
			RouteReason:   a.RouteReason,
			RequestedTier: reqTier,
			ActualTier:    actTier,
			BorrowReason:  borrowReason,
			TierLabel:     tierLabel,
			Outcome:       string(a.Outcome),
			ErrorExcerpt:  a.ErrorExcerpt,
			Exit:          a.Exit,
			BaseCommit:    a.BaseCommit,
			HeadCommit:    a.HeadCommit,
			Events:        evs,
			LogTailURL:    "/attempts/" + a.ID + "/output.log",
			Ended:         !a.EndedAt.IsZero(),
			Evidence:      roots.EvidenceRefs(home, a.ID, a.PromptPath),
		})
	}
	return view, nil
}

func cardHistory(ctx context.Context, db *store.Store, id string) ([]historyEvent, error) {
	events, err := db.ListEvents(ctx, "card:"+id)
	if err != nil {
		return nil, err
	}
	out := []historyEvent{}
	for _, event := range events {
		if event.Type != "review_verdict" && event.Type != "rework" {
			continue
		}
		ts := ""
		if !event.TS.IsZero() {
			ts = event.TS.UTC().Format(time.RFC3339Nano)
		}
		out = append(out, historyEvent{TS: ts, Type: event.Type, Data: eventData(event.Data)})
	}
	return out, nil
}

func loadHistory(ctx context.Context, db *store.Store, query, status string, page int) (*historyView, error) {
	if page < 1 {
		page = 1
	}
	objectives, err := db.ListObjectives(ctx, "")
	if err != nil {
		return nil, err
	}
	cards, err := db.ListCards(ctx, "")
	if err != nil {
		return nil, err
	}
	items := []historyItem{}
	for _, o := range objectives {
		if o.Status != model.ObjectiveDone && o.Status != model.ObjectiveCanceled {
			continue
		}
		items = append(items, historyItem{Kind: "objective", ID: o.ID, Title: o.Title, Status: string(o.Status)})
	}
	for _, c := range cards {
		if !legacyImported(c) {
			continue
		}
		items = append(items, historyItem{
			Kind:         "card",
			ID:           c.ID,
			Title:        c.Title,
			Status:       string(c.Status),
			LegacyStatus: c.Legacy.Status,
			LegacySource: c.Legacy.SourcePath,
			LegacyReason: c.Legacy.Reason,
		})
	}
	items = filterHistory(items, query, status)
	sort.Slice(items, func(i, j int) bool {
		if items[i].ID == items[j].ID {
			return items[i].Kind < items[j].Kind
		}
		return items[i].ID < items[j].ID
	})
	total := len(items)
	page = clampHistoryPage(page, total)
	start64 := int64(page-1) * int64(historyPageSize)
	if start64 < 0 || start64 > int64(total) {
		start64 = int64(total)
	}
	start := int(start64)
	end := start + historyPageSize
	if end > total {
		end = total
	}
	pageItems := items[start:end]
	if pageItems == nil {
		pageItems = []historyItem{}
	}
	return &historyView{
		Query:    query,
		Status:   status,
		Page:     page,
		PageSize: historyPageSize,
		Total:    total,
		Items:    pageItems,
	}, nil
}

func filterHistory(items []historyItem, query, status string) []historyItem {
	query = strings.TrimSpace(query)
	status = strings.TrimSpace(status)
	if query == "" && status == "" {
		return items
	}
	q := strings.ToLower(query)
	out := make([]historyItem, 0, len(items))
	for _, item := range items {
		if status != "" && !strings.EqualFold(item.Status, status) && !strings.EqualFold(item.LegacyStatus, status) {
			continue
		}
		if q != "" {
			blob := strings.ToLower(item.ID + "\n" + item.Title + "\n" + item.Status + "\n" + item.LegacyStatus + "\n" + item.LegacySource + "\n" + item.LegacyReason)
			if !strings.Contains(blob, q) {
				continue
			}
		}
		out = append(out, item)
	}
	return out
}

// nestNodes builds the display forest for one objective. Each node's parent
// string stays as stored. A cycle, including a self-parent, is shown by
// omitting one back-edge so every stored node appears once and child lists
// stay acyclic. A node whose parent is missing from this objective stays a
// display root, as does a node with an empty parent.
func nestNodes(flat []nodeView) []nodeView {
	order := make([]string, 0, len(flat))
	byID := make(map[string]nodeView, len(flat))
	for _, n := range flat {
		if _, ok := byID[n.ID]; ok {
			continue
		}
		byID[n.ID] = n
		order = append(order, n.ID)
	}
	childrenOf := make(map[string][]string, len(order))
	for _, id := range order {
		n := byID[id]
		if n.Parent == "" || n.Parent == n.ID {
			continue
		}
		if _, ok := byID[n.Parent]; !ok {
			continue
		}
		childrenOf[n.Parent] = append(childrenOf[n.Parent], id)
	}

	visited := make(map[string]bool, len(order))
	inStack := make(map[string]bool, len(order))
	drop := make(map[string]map[string]bool)
	var walk func(string)
	walk = func(id string) {
		if visited[id] {
			return
		}
		visited[id] = true
		inStack[id] = true
		for _, child := range childrenOf[id] {
			if inStack[child] {
				if drop[id] == nil {
					drop[id] = map[string]bool{}
				}
				drop[id][child] = true
				continue
			}
			walk(child)
		}
		inStack[id] = false
	}
	for _, id := range order {
		n := byID[id]
		if n.Parent == "" || n.Parent == id || byID[n.Parent].ID == "" {
			walk(id)
		}
	}
	for _, id := range order {
		if !visited[id] {
			walk(id)
		}
	}

	var build func(string) nodeView
	build = func(id string) nodeView {
		n := byID[id]
		kids := childrenOf[id]
		n.Children = make([]nodeView, 0, len(kids))
		for _, child := range kids {
			if drop[id][child] {
				continue
			}
			n.Children = append(n.Children, build(child))
		}
		return n
	}
	isChild := make(map[string]bool, len(order))
	for parent, kids := range childrenOf {
		for _, child := range kids {
			if drop[parent][child] {
				continue
			}
			isChild[child] = true
		}
	}
	out := make([]nodeView, 0, len(order))
	for _, id := range order {
		if isChild[id] {
			continue
		}
		out = append(out, build(id))
	}
	return out
}

// eventData prepares one stored attempt-event payload for a JSON response.
// Valid JSON is left unchanged. Empty data becomes {}. Any other text is
// encoded as a JSON string so one bad event does not fail the card.
func eventData(data json.RawMessage) json.RawMessage {
	if len(data) == 0 {
		return json.RawMessage(`{}`)
	}
	if json.Valid(data) {
		return data
	}
	encoded, err := json.Marshal(string(data))
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return encoded
}

func windowRemaining(w model.QuotaWindow) *float64 {
	if w.LimitTokens == 0 && w.LimitRequests == 0 {
		return nil
	}
	v := w.Remaining
	return &v
}

func (w windowView) RemainingLabel() string {
	if w.Remaining == nil {
		return "未知"
	}
	return strconv.FormatFloat(*w.Remaining, 'f', -1, 64)
}

func (e eventView) DataText() string {
	return string(e.Data)
}

func clampHistoryPage(page, total int) int {
	if page < 1 {
		return 1
	}
	pages := 1
	if total > 0 {
		pages = int((int64(total) + int64(historyPageSize) - 1) / int64(historyPageSize))
	}
	if pages < 1 {
		pages = 1
	}
	if page > pages {
		return pages
	}
	return page
}
