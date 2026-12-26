package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

type ReviewModelSelectionConfig struct {
	Default route.ReviewModelMode                    `json:"default"`
	ByKind  map[model.CardKind]route.ReviewModelMode `json:"by_kind"`
}

func applyReviewModelSelection(cfg *Config, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var c ReviewModelSelectionConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		cfg.Warnings = append(cfg.Warnings, "invalid review_model_selection")
		return
	}
	if c.Default != "" && !c.Default.Valid() {
		cfg.Warnings = append(cfg.Warnings, "invalid review_model_selection.default")
		c.Default = ""
	}
	for kind, mode := range c.ByKind {
		if !kindKnown(kind) || !mode.Valid() {
			cfg.Warnings = append(cfg.Warnings, "invalid review_model_selection.by_kind."+string(kind))
			delete(c.ByKind, kind)
		}
	}
	cfg.ReviewModelSelection = c
}

func (c ReviewModelSelectionConfig) Routing(ctx context.Context, db *store.Store, home string, card model.Card) (route.ReviewRouting, error) {
	if card.Kind != model.KindReview {
		return route.ReviewRouting{}, nil
	}
	bind, err := db.BatchReviewBinding(ctx, card)
	if err != nil {
		return route.ReviewRouting{}, err
	}
	if bind != nil {
		// PreferDifferent removes all author families when any independent
		// route qualifies. Otherwise the normal stable ranking breaks ties.
		return route.ReviewRouting{Mode: route.PreferDifferent, ExcludeFamilies: bind.AuthorFamilies}, nil
	}
	kind, subject := model.KindReview, ""
	id, _ := model.ReviewSubject(card)
	if id != card.ID {
		source, err := db.GetCard(ctx, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return route.ReviewRouting{}, err
		}
		if err == nil {
			kind, subject = source.Kind, source.ID
		}
	}
	mode := c.ByKind[kind]
	if !mode.Valid() {
		mode = c.Default
	}
	if !mode.Valid() {
		mode = route.PreferDifferent
	}
	policy := route.ReviewRouting{Mode: mode}
	if subject == "" || mode == route.AllowSame {
		return policy, nil
	}
	attempts, err := db.ListAttempts(ctx, subject)
	if err != nil {
		return route.ReviewRouting{}, err
	}
	var author model.Attempt
	for _, a := range attempts {
		if a.Outcome == model.OutcomePassed && (author.ID == "" || a.Index > author.Index) {
			author = a
		}
	}
	if author.ID == "" {
		return policy, nil
	}
	policy.AuthorModel = strings.TrimSpace(author.RouteReason.ResolvedModel)
	if policy.AuthorModel == "" {
		policy.AuthorModel = strings.TrimSpace(author.Route.Model)
	}
	if policy.AuthorModel != "" {
		policy.ResolveModel = reviewModelResolver(home)
	}
	return policy, nil
}

func reviewModelResolver(home string) func(model.Channel, string) string {
	invalid, loaded, engines, _ := runner.LoadEngineConfig(home)
	return func(ch model.Channel, name string) string {
		if ch.Runner == model.RunnerClaude && ch.EngineProfile != "" {
			raw, _ := runner.ResolveEngineJSON(invalid, loaded, engines, ch.EngineProfile)
			if profile, ok := runner.ParseEngineProfile(raw); ok {
				return runner.MapEngineModel(profile, name)
			}
		}
		return name
	}
}
