package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/metrics"
	"github.com/OttoPrua/Cardex/internal/store"
)

func cmdMetrics(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	purpose := "print read-only node-level observability metrics from stored data. " +
		metricsHelpDefinitions()
	fs := newFlagSet("metrics", purpose, "[--objective <id>] [--since <RFC3339>] [--until <RFC3339>]", stdout, stderr)
	objective := fs.String("objective", "", "only report this objective")
	sinceRaw := fs.String("since", "", "RFC3339 time; include attempts started at or after it")
	untilRaw := fs.String("until", "", "RFC3339 time; include attempts started before it")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "metrics [--objective <id>] [--since <RFC3339>] [--until <RFC3339>] [--json]")
		return 2
	}
	filter := metrics.Filter{Objective: strings.TrimSpace(*objective)}
	if flagSeen(fs, "since") {
		parsed, err := parseChangesSince(*sinceRaw, "--since")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		filter.Since = &parsed
	}
	if flagSeen(fs, "until") {
		parsed, err := parseChangesSince(*untilRaw, "--until")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		filter.Until = &parsed
	}
	if filter.Since != nil && filter.Until != nil && !filter.Since.Before(*filter.Until) {
		fmt.Fprintln(stderr, "--since must be before --until")
		return 2
	}
	dir, err := homePath(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := homeguard.Check(dir); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	dbPath := filepath.Join(dir, "cardex.db")
	info, statErr := os.Stat(dbPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			fmt.Fprintln(stderr, "metrics: database does not exist")
			return 1
		}
		fmt.Fprintln(stderr, statErr)
		return 1
	}
	if !info.Mode().IsRegular() {
		fmt.Fprintln(stderr, "metrics: database does not exist")
		return 1
	}
	var report metrics.Report
	var readErr error
	err = store.Inspect(dbPath, func(db *store.Store) {
		readErr = db.WithTx(context.Background(), func(ctx context.Context) error {
			var err error
			report, err = metrics.Compute(ctx, db, filter)
			return err
		})
	})
	if err != nil {
		fmt.Fprintln(stderr, metricsReadMessage(err))
		return 1
	}
	if readErr != nil {
		fmt.Fprintln(stderr, metricsReadMessage(readErr))
		return 1
	}
	if asJSON {
		return writeJSON(stdout, report)
	}
	writeMetrics(stdout, report)
	return 0
}

func metricsHelpDefinitions() string {
	d := metrics.MetricDefinitions()
	return "tokens_per_frozen_node: " + d.TokensPerFrozenNode + " " +
		"no_progress_attempt_rate: " + d.NoProgressAttemptRate + " " +
		"research_reuse_rate: " + d.ResearchReuseRate + " " +
		"tier_borrow_rate: " + d.TierBorrowRate + " " +
		"unknown_usage: " + d.UnknownUsage + " " +
		"time_range: " + d.TimeRange
}

func metricsReadMessage(err error) string {
	if err == nil {
		return ""
	}
	if metrics.IsObjectiveNotFound(err) {
		return "metrics: " + err.Error()
	}
	if errors.Is(err, sql.ErrNoRows) || os.IsNotExist(err) {
		return "metrics: database does not exist"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") || strings.Contains(msg, "schema_migrations") || strings.Contains(msg, "not a database") {
		return "metrics: database schema cannot be queried: " + err.Error()
	}
	return err.Error()
}

func writeMetrics(stdout io.Writer, report metrics.Report) {
	fmt.Fprintln(stdout, "definitions")
	fmt.Fprintf(stdout, "tokens_per_frozen_node\t%s\n", report.Definitions.TokensPerFrozenNode)
	fmt.Fprintf(stdout, "no_progress_attempt_rate\t%s\n", report.Definitions.NoProgressAttemptRate)
	fmt.Fprintf(stdout, "research_reuse_rate\t%s\n", report.Definitions.ResearchReuseRate)
	fmt.Fprintf(stdout, "tier_borrow_rate\t%s\n", report.Definitions.TierBorrowRate)
	fmt.Fprintf(stdout, "unknown_usage\t%s\n", report.Definitions.UnknownUsage)
	fmt.Fprintf(stdout, "time_range\t%s\n", report.Definitions.TimeRange)
	if report.Since != "" || report.Until != "" {
		fmt.Fprintf(stdout, "range\tsince=%s\tuntil=%s\n", emptyDash(report.Since), emptyDash(report.Until))
	}
	if len(report.Objectives) == 0 && len(report.Nodes) == 0 {
		fmt.Fprintln(stdout, "no design nodes")
	}
	for _, row := range report.Objectives {
		fmt.Fprintf(stdout, "objective\t%s\tfrozen_nodes=%d\tknown_tokens=%s\tunknown_usage_attempts=%d\tfrozen_known_tokens=%s\tfrozen_unknown_usage_attempts=%d\ttokens_per_frozen_node=%s\tno_progress_attempt_rate=%s\tresearch_reuse_rate=%s\ttier_borrow_rate=%s\n",
			row.Objective, row.FrozenNodes,
			formatKnownTokens(row.Tokens), row.Tokens.UnknownUsageAttempts,
			formatKnownTokens(row.FrozenTokens), row.FrozenTokens.UnknownUsageAttempts,
			formatOptionalFloat(row.TokensPerFrozenNode, row.TokensPerFrozenStatus),
			formatRate(row.NoProgressAttempts), formatRate(row.ResearchReuse), formatRate(row.TierBorrow))
	}
	for _, row := range report.Nodes {
		fmt.Fprintf(stdout, "node\t%s\t%s\t%s\tknown_tokens=%s\tunknown_usage_attempts=%d\tattempts=%d\tno_progress_attempt_rate=%s\tresearch_reuse_rate=%s\ttier_borrow_rate=%s\n",
			row.Objective, row.Node, row.Status,
			formatKnownTokens(row.Tokens), row.Tokens.UnknownUsageAttempts, row.Tokens.Attempts,
			formatRate(row.NoProgressAttempts), formatRate(row.ResearchReuse), formatRate(row.TierBorrow))
	}
}

func formatKnownTokens(tokens metrics.TokenTotals) string {
	if tokens.Overflow || tokens.KnownTokens == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%d", *tokens.KnownTokens)
}

func formatOptionalFloat(v *float64, status string) string {
	if v == nil {
		if status != "" {
			return status
		}
		return "unavailable"
	}
	return fmt.Sprintf("%g", *v)
}

func formatRate(rate metrics.Rate) string {
	if rate.Value == nil {
		text := rate.Unavailable
		if text == "" {
			text = "unavailable"
		}
		if rate.Unknown > 0 {
			return fmt.Sprintf("%s unknown=%d", text, rate.Unknown)
		}
		return text
	}
	text := fmt.Sprintf("%g (%d/%d)", *rate.Value, rate.Numerator, rate.Denominator)
	if rate.Unknown > 0 {
		text += fmt.Sprintf(" unknown=%d", rate.Unknown)
	}
	return text
}

func emptyDash(v string) string {
	if v == "" {
		return "-"
	}
	return v
}
