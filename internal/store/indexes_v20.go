package store

import "context"

// v20Indexes installs additive partial and composite indexes on existing v20
// tables without changing latestSchema or schema_migrations.
var v20Indexes = []string{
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
}

func (s *Store) ensureV20Indexes(ctx context.Context) error {
	for _, stmt := range v20Indexes {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
