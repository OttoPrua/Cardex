package store

import (
	"strings"
	"testing"
)

func TestDesignStepQueryPlans(t *testing.T) {
	db, _ := openPR9TestStore(t)
	// With just the original card_id index, the per-card latest-attempt
	// probe needs a temporary sort even when LIMIT is one.
	before := explainPlan(t, db, `SELECT id FROM attempts INDEXED BY attempts_card
        WHERE card_id=? ORDER BY attempt_index DESC,id LIMIT 1`, "card")
	if !strings.Contains(before, "TEMP B-TREE") {
		t.Fatalf("unexpected baseline plan: %s", before)
	}
	for _, tc := range []struct {
		name, sql string
		args      int
		index     string
	}{
		{"objective", "SELECT id,mode,status FROM objectives WHERE id=?", 1, "sqlite_autoindex_objectives"},
		{"project", "SELECT repo_path FROM projects WHERE id=?", 1, "sqlite_autoindex_projects"},
		{"node", nodeSelect + " WHERE id=?", 1, "sqlite_autoindex_design_nodes"},
		{"batch", `SELECT id,ts,entity,event_type,data FROM events
            WHERE (entity IN (SELECT 'card:' || id FROM cards WHERE objective_id=?) AND event_type IN (?,?))
            OR (entity=? AND event_type=?) ORDER BY rowid`, 5, "INDEX events"},
		{"optional-completion", `SELECT id,ts,entity,event_type,data FROM events
            WHERE entity=? AND event_type IN (?,?,?,?,?,?,?) ORDER BY rowid`, 8, "INDEX events"},
		{"nodes", nodeSelect + " WHERE objective_id=? ORDER BY id", 1, "design_nodes_objective_id_v20"},
		{"questions", questionSelect + " WHERE objective_id=? ORDER BY id", 1, "questions_objective_id_v20"},
		{"step-questions", stepQuestionsSQL, 1, "questions_objective_id_v20"},
		{"scheduled", objectiveSelect + schedulingObjectivesWhere + " ORDER BY id", 2, "objectives_scheduling_v20"},
		{"claims", "SELECT id,card_id,path,symbol FROM claims WHERE card_id IN (?,?) ORDER BY card_id,id", 2, "claims_card_id_v20"},
		{"cards", stepCardsSQL, 1, "COVERING INDEX cards_step_v20"},
		{"absorb", designTerminalsSQL, 5, "attempts_card_index_id_v20"},
		{"has-event", hasEventSQL, 2, "COVERING INDEX events"},
		{"merge-times", nodeMergeTimesSQL, 2, "INDEX events"},
		{"entity-events", entityEventsSQL, 2, "INDEX events"},
		{"step-events", stepEventsSQL, 8, "events_type_entity_v20"},
		{"step-attempts", stepAttemptsSQL, 1, "attempts_card"},
		{"notice-events", noticeEventsSQL, 0, "events_type_entity_v20"},
		{"completion", mayCompleteSQL, 7, "design_nodes_objective_id_v20"},
		{"attempts", attemptSelectAliased + " JOIN cards AS c ON c.id = a.card_id WHERE c.objective_id = ? ORDER BY a.card_id, a.id", 1, "attempts_card"},
		{"fact", "SELECT answer FROM objective_facts WHERE objective_id=? AND fact_key=?", 2, "sqlite_autoindex_objective_facts"},
		{"profile", "SELECT data FROM events WHERE entity=? AND event_type=? ORDER BY rowid DESC LIMIT 1", 2, "INDEX events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := make([]any, tc.args)
			for i := range args {
				args[i] = "id"
			}
			plan := explainPlan(t, db, tc.sql, args...)
			if (tc.name == "cards" || strings.HasSuffix(tc.index, "_id_v20")) && strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("unexpected temporary sort for %s:\n%s", tc.name, plan)
			}
			if !strings.Contains(plan, tc.index) || strings.Contains(strings.ReplaceAll(plan, "SCAN CONSTANT ROW", ""), "SCAN ") {
				t.Fatalf("unexpected plan for %s:\n%s", tc.name, plan)
			}
		})
	}
}
