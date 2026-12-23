package store

import "context"

// v20Indexes installs additive partial indexes on existing v20 tables
// without changing latestSchema or schema_migrations.
var v20Indexes = []string{
	`CREATE INDEX IF NOT EXISTS attempts_open_v20
	ON attempts(channel, card_id, id)
	WHERE outcome = '' AND exited = 0 AND ended_at = ''`,
	`CREATE INDEX IF NOT EXISTS attempts_ended_v20
	ON attempts(rtrim(ended_at, 'Z'), channel, id)
	WHERE ended_at <> ''`,
}

func (s *Store) ensureV20Indexes(ctx context.Context) error {
	for _, stmt := range v20Indexes {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
