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
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func isSimilarQuestionsQuery(rest []string) bool {
	return len(rest) >= 2 && rest[0] == "node" && rest[1] == "similar-questions"
}

func nodeSimilarQuestions(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("node similar-questions", "report similar open questions without changing stored questions", "[--objective <id>] [--node <id>] --json", stdout, stderr)
	objective := fs.String("objective", "", "only inspect this objective")
	nodeID := fs.String("node", "", "only inspect this design node")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "node similar-questions [--objective <id>] [--node <id>] [--json]")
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
			fmt.Fprintln(stderr, "similar-questions: database does not exist")
			return 1
		}
		fmt.Fprintln(stderr, statErr)
		return 1
	}
	if !info.Mode().IsRegular() {
		fmt.Fprintln(stderr, "similar-questions: database does not exist")
		return 1
	}

	var report loop.SimilarQuestionReport
	var readErr error
	err = store.Inspect(dbPath, func(db *store.Store) {
		report, readErr = loadSimilarQuestions(db, strings.TrimSpace(*objective), strings.TrimSpace(*nodeID))
	})
	if err != nil {
		fmt.Fprintln(stderr, similarQuestionsReadMessage(err))
		return 1
	}
	if readErr != nil {
		fmt.Fprintln(stderr, similarQuestionsReadMessage(readErr))
		return 1
	}
	if asJSON {
		return writeJSON(stdout, report)
	}
	writeSimilarQuestions(stdout, report)
	return 0
}

func loadSimilarQuestions(db *store.Store, objective, nodeID string) (loop.SimilarQuestionReport, error) {
	ctx := context.Background()
	if objective != "" {
		if _, err := db.GetObjective(ctx, objective); err != nil {
			return loop.SimilarQuestionReport{}, err
		}
	}
	var nodes []model.DesignNode
	if nodeID != "" {
		n, err := db.GetNode(ctx, nodeID)
		if err != nil {
			return loop.SimilarQuestionReport{}, err
		}
		if objective != "" && n.Objective != objective {
			return loop.SimilarQuestionReport{}, fmt.Errorf("node %q is not in objective %q", nodeID, objective)
		}
		nodes = []model.DesignNode{n}
	} else {
		listed, err := db.ListNodes(ctx, objective)
		if err != nil {
			return loop.SimilarQuestionReport{}, err
		}
		nodes = listed
	}
	return loop.GroupSimilarOpenQuestions(nodes), nil
}

func writeSimilarQuestions(w io.Writer, report loop.SimilarQuestionReport) {
	if len(report.Groups) == 0 {
		fmt.Fprintln(w, "no similar open questions")
		return
	}
	for _, g := range report.Groups {
		scope := g.Scope
		if g.Node != "" {
			fmt.Fprintf(w, "%s %s/%s %s %.2f\n", scope, g.Objective, g.Node, g.Reason, g.Score)
		} else {
			fmt.Fprintf(w, "%s %s %s %.2f\n", scope, g.Objective, g.Reason, g.Score)
		}
		for _, q := range g.Questions {
			fmt.Fprintf(w, "  %s %s %s\n", q.Node, q.ID, q.Text)
		}
	}
}

func similarQuestionsReadMessage(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "similar-questions: objective or node not found"
	}
	if os.IsNotExist(err) {
		return "similar-questions: database does not exist"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") || strings.Contains(msg, "schema_migrations") || strings.Contains(msg, "not a database") {
		return "similar-questions: database schema cannot be queried: " + err.Error()
	}
	return err.Error()
}
