package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

type cardReceipt struct {
	ID                string           `json:"id"`
	Status            model.CardStatus `json:"status"`
	Outcome           model.Outcome    `json:"outcome"`
	ReviewVerdict     string           `json:"review_verdict"`
	ReviewHead        string           `json:"review_head"`
	Merged            bool             `json:"merged"`
	SummaryFirstLine  string           `json:"summary_first_line"`
	PendingQuestionID string           `json:"pending_question_id"`
}

func isCardReceipt(args []string) bool {
	if len(args) < 3 || args[0] != "card" || args[1] != "show" {
		return false
	}
	args = args[2:]
	on := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		_, value, explicit := strings.Cut(arg, "=")
		switch flagToken(arg) {
		case "attempts", "origin":
			if !explicit {
				i++
			}
		case "receipt":
			enabled, err := strconv.ParseBool(value)
			on = !explicit || err != nil || enabled
		}
	}
	return on
}

func showCardReceipts(home string, ids []string, stdout, stderr io.Writer) int {
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	receipts := make([]cardReceipt, 0, len(ids))
	var readErr error
	err = store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		readErr = db.WithTx(context.Background(), func(ctx context.Context) error {
			for _, id := range ids {
				receipt, err := loadCardReceipt(ctx, db, dir, id)
				if err != nil {
					return fmt.Errorf("card %s: %w", id, err)
				}
				receipts = append(receipts, receipt)
			}
			return nil
		})
	})
	if err == nil {
		err = readErr
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeJSON(stdout, receipts)
}

func loadCardReceipt(ctx context.Context, db *store.Store, home, id string) (cardReceipt, error) {
	c, err := db.GetCard(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	attempts, err := db.ListAttempts(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	r := cardReceipt{
		ID: c.ID, Status: c.Status, Merged: c.Status == model.CardMerged,
		ReviewVerdict: "unknown", ReviewHead: harvest.VerdictUnknown,
	}
	var latest model.Attempt
	for _, a := range attempts {
		if a.Outcome != "" && (latest.ID == "" || a.Index > latest.Index ||
			(a.Index == latest.Index && a.EndedAt.After(latest.EndedAt))) {
			latest = a
		}
	}
	if latest.ID != "" {
		r.Outcome = latest.Outcome
		r.SummaryFirstLine = receiptSummaryLine(home, latest)
	}
	q, err := db.FindPendingCardQuestion(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	if q != nil {
		r.PendingQuestionID = q.ID
	}
	progress, err := db.ReviewProgress(ctx, id)
	if err != nil {
		return cardReceipt{}, err
	}
	if progress.Verdict != "" {
		r.ReviewVerdict = progress.Verdict
		if latest.ID != "" {
			r.ReviewHead, err = receiptReviewHead(ctx, db, home, latest, progress)
		}
	}
	return r, err
}

func receiptReviewHead(ctx context.Context, db *store.Store, home string, candidate model.Attempt, progress store.ReviewProgress) (string, error) {
	pack, err := harvest.LoadShortEvidence(home, candidate)
	if err != nil {
		return harvest.VerdictUnknown, nil
	}
	events, err := db.ListEvents(ctx, "card:"+candidate.Card)
	if err != nil {
		return harvest.VerdictUnknown, err
	}
	for _, e := range slices.Backward(events) {
		if e.Type != "review_verdict" {
			continue
		}
		var verdict struct {
			ReviewCard    string                    `json:"review_card_id"`
			ReviewAttempt string                    `json:"review_attempt_id"`
			Verdict       string                    `json:"verdict"`
			Coordinate    harvest.VerdictCoordinate `json:"verdict_coordinate"`
		}
		if json.Unmarshal(e.Data, &verdict) != nil || verdict.ReviewCard != progress.ReviewCardID ||
			verdict.ReviewAttempt != progress.AttemptID {
			continue
		}
		if verdict.Verdict == progress.Verdict && verdict.Coordinate.Status == harvest.VerdictBound &&
			verdict.Coordinate.Base == pack.Base && verdict.Coordinate.Head == pack.Head {
			return pack.Head, nil
		}
		break
	}
	return harvest.VerdictUnknown, nil
}

func receiptSummaryLine(home string, a model.Attempt) string {
	if !cardSafeID(a.ID) {
		return ""
	}
	f, err := os.Open(filepath.Join(roots.AttemptDir(home, a.ID, a.PromptPath), "result.md"))
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	inConclusion := false
	inFacts := false
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\uFEFF"))
		if strings.HasPrefix(line, "## ") {
			inFacts = line == "## 事实"
			inConclusion = inFacts || line == "## 结论" || line == "## 复核结论" || line == "## backlog"
			continue
		}
		if inFacts && strings.HasPrefix(line, "### ") {
			continue
		}
		if inConclusion && line != "" {
			return clipBriefText(line)
		}
	}
	return ""
}
