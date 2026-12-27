package store

import "context"

// v20Indexes installs additive partial and composite indexes on existing v20
// tables without changing latestSchema or schema_migrations.
var v20Indexes = []string{
	`CREATE INDEX IF NOT EXISTS objectives_scheduling_v20 ON objectives(status,mode,review,id)`,
	`CREATE INDEX IF NOT EXISTS questions_unanswered_v20 ON questions(answer,id) WHERE answer=''`,
	`CREATE INDEX IF NOT EXISTS cards_merge_work_v20 ON cards(status,objective_id) WHERE ` + mergeWork,
	// Keep the step projection together. Reading fields after body from the
	// table can otherwise walk the overflow pages of every historical card.
	`CREATE INDEX IF NOT EXISTS cards_step_v20 ON cards(objective_id,id,status,kind,node_id,
		requires,wait_reason,deps,strict_deps,base,author_family,soft_tokens,hard_tokens)`,
	`CREATE INDEX IF NOT EXISTS design_nodes_objective_id_v20 ON design_nodes(objective_id,id)`,
	`CREATE INDEX IF NOT EXISTS questions_objective_id_v20 ON questions(objective_id,id)`,
	`CREATE INDEX IF NOT EXISTS claims_card_id_v20 ON claims(card_id,id)`,
	`CREATE INDEX IF NOT EXISTS attempts_card_index_id_v20 ON attempts(card_id,attempt_index DESC,id)`,
	`CREATE INDEX IF NOT EXISTS attempts_open_v20
	ON attempts(channel, card_id, id)
	WHERE outcome = '' AND exited = 0 AND ended_at = ''`,
	`CREATE INDEX IF NOT EXISTS attempts_ended_v20
	ON attempts(rtrim(ended_at, 'Z'), channel, id)
	WHERE ended_at <> ''`,
	`CREATE INDEX IF NOT EXISTS attempts_harvest_v20
	ON attempts(ended_at, id)
	WHERE outcome = '' AND (ended_at <> '' OR exited <> 0)`,
	`CREATE INDEX IF NOT EXISTS attempts_live_host_v20
	ON attempts(pid, id)
	WHERE pid > 0 AND exited = 0 AND ended_at = ''`,
	`CREATE INDEX IF NOT EXISTS attempts_branch_v20
	ON attempts(branch, card_id)`,
	`CREATE INDEX IF NOT EXISTS cards_objective_status_v20
	ON cards(objective_id, status, id)`,
	// v20 cards have no created_at. ListCards orders by id within an objective.
	`CREATE INDEX IF NOT EXISTS idx_cards_obj_created_id_v20
	ON cards(objective_id, id)`,
	`CREATE INDEX IF NOT EXISTS events_type_entity_v20
	ON events(event_type, entity)`,
	`CREATE INDEX IF NOT EXISTS events_merge_intent_v20
	ON events(event_type,entity,json_extract(data,'$.operation_id')) WHERE ` + mergeIntentFilter,
	`CREATE INDEX IF NOT EXISTS events_merge_closed_v20
	ON events(entity,json_extract(data,'$.operation_id')) WHERE ` + mergeClosedFilter,
}

func (s *Store) ensureV20Indexes(ctx context.Context) error {
	for _, stmt := range v20Indexes {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
