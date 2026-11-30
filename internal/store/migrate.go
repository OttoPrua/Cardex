package store

var migration1 = []string{
	`CREATE TABLE projects (
		id TEXT PRIMARY KEY,
		repo_path TEXT NOT NULL,
		worktree_root TEXT NOT NULL,
		test_cmd TEXT NOT NULL,
		design_dir TEXT NOT NULL,
		forbidden_paths TEXT NOT NULL
	)`,
	`CREATE TABLE objectives (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		title TEXT NOT NULL,
		acceptance TEXT NOT NULL,
		soft_tokens INTEGER NOT NULL,
		hard_tokens INTEGER NOT NULL,
		priority INTEGER NOT NULL,
		mode TEXT NOT NULL,
		freeze_mode TEXT NOT NULL,
		origin TEXT NOT NULL,
		status TEXT NOT NULL,
		integration_branch TEXT NOT NULL,
		channel TEXT NOT NULL,
		model TEXT NOT NULL
	)`,
	`CREATE TABLE design_nodes (
		id TEXT PRIMARY KEY,
		objective_id TEXT NOT NULL,
		parent_id TEXT NOT NULL,
		layer TEXT NOT NULL,
		doc_path TEXT NOT NULL,
		open_questions TEXT NOT NULL,
		status TEXT NOT NULL
	)`,
	`CREATE TABLE cards (
		id TEXT PRIMARY KEY,
		objective_id TEXT NOT NULL,
		node_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		title TEXT NOT NULL,
		body TEXT NOT NULL,
		tier TEXT NOT NULL,
		requires TEXT NOT NULL,
		deps TEXT NOT NULL,
		acceptance TEXT NOT NULL,
		base TEXT NOT NULL,
		status TEXT NOT NULL,
		wait_reason TEXT NOT NULL,
		rework_count INTEGER NOT NULL,
		legacy TEXT NOT NULL,
		channel TEXT NOT NULL,
		model TEXT NOT NULL,
		rework_note TEXT NOT NULL,
		author_family TEXT NOT NULL,
		soft_tokens INTEGER NOT NULL,
		hard_tokens INTEGER NOT NULL
	)`,
	`CREATE TABLE claims (
		id TEXT PRIMARY KEY,
		card_id TEXT NOT NULL,
		path TEXT NOT NULL,
		symbol TEXT NOT NULL
	)`,
	`CREATE INDEX claims_card ON claims(card_id)`,
	`CREATE TABLE attempts (
		id TEXT PRIMARY KEY,
		card_id TEXT NOT NULL,
		attempt_index INTEGER NOT NULL,
		channel TEXT NOT NULL,
		model TEXT NOT NULL,
		route_reason TEXT NOT NULL,
		worktree TEXT NOT NULL,
		branch TEXT NOT NULL,
		base_commit TEXT NOT NULL,
		head_commit TEXT NOT NULL,
		pid INTEGER NOT NULL,
		started_at TEXT NOT NULL,
		ended_at TEXT NOT NULL,
		exit_code INTEGER NOT NULL,
		exited INTEGER NOT NULL,
		usage TEXT NOT NULL,
		outcome TEXT NOT NULL,
		error_class TEXT NOT NULL,
		error_excerpt TEXT NOT NULL,
		prompt_path TEXT NOT NULL
	)`,
	`CREATE INDEX attempts_card ON attempts(card_id)`,
	`CREATE TABLE channels (
		id TEXT PRIMARY KEY,
		runner TEXT NOT NULL,
		engine_profile TEXT NOT NULL,
		source_group TEXT NOT NULL,
		family TEXT NOT NULL,
		tier TEXT NOT NULL,
		models TEXT NOT NULL,
		concurrency INTEGER NOT NULL,
		quota_windows TEXT NOT NULL,
		redline REAL NOT NULL,
		health TEXT NOT NULL,
		last_error TEXT NOT NULL
	)`,
	`CREATE TABLE positioning (
		id TEXT PRIMARY KEY,
		version INTEGER NOT NULL,
		model TEXT NOT NULL,
		family TEXT NOT NULL,
		tiers TEXT NOT NULL,
		capabilities TEXT NOT NULL,
		preference INTEGER NOT NULL,
		kinds TEXT NOT NULL DEFAULT '[]'
	)`,
	`CREATE TABLE questions (
		id TEXT PRIMARY KEY,
		objective_id TEXT NOT NULL,
		scope TEXT NOT NULL,
		scope_kind TEXT NOT NULL,
		kind TEXT NOT NULL,
		text TEXT NOT NULL,
		options TEXT NOT NULL,
		answer TEXT NOT NULL,
		deliveries TEXT NOT NULL
	)`,
	`CREATE TABLE events (
		id TEXT PRIMARY KEY,
		ts TEXT NOT NULL,
		entity TEXT NOT NULL,
		event_type TEXT NOT NULL,
		data TEXT NOT NULL
	)`,
}

var migration14 = []string{
	`CREATE TABLE IF NOT EXISTS strong_producers (
		attempt_id TEXT PRIMARY KEY, card_id TEXT NOT NULL, worktree TEXT NOT NULL,
		run_id TEXT NOT NULL, stage_id TEXT NOT NULL, role TEXT NOT NULL, seat TEXT NOT NULL,
		token TEXT NOT NULL UNIQUE, claimed INTEGER NOT NULL DEFAULT 0 CHECK(claimed IN (0,1)),
		claim_token TEXT NOT NULL DEFAULT '', manifest_sha TEXT NOT NULL DEFAULT '',
		bundle_sha TEXT NOT NULL DEFAULT '', task_sha TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS strong_tasks (
		run_id TEXT PRIMARY KEY, sha TEXT NOT NULL, size INTEGER NOT NULL, body BLOB NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS strong_artifacts (
		run_id TEXT NOT NULL, stage_id TEXT NOT NULL, attempt_id TEXT NOT NULL UNIQUE,
		card_id TEXT NOT NULL, role TEXT NOT NULL, seat TEXT NOT NULL, origin TEXT NOT NULL, format TEXT NOT NULL,
		sha TEXT NOT NULL, size INTEGER NOT NULL, body BLOB NOT NULL, references_json TEXT NOT NULL, references_sha TEXT NOT NULL, envelope_sha TEXT NOT NULL,
		PRIMARY KEY(run_id, stage_id)
	)`,
	`CREATE TABLE IF NOT EXISTS strong_input_bindings (
		run_id TEXT NOT NULL, target_stage TEXT NOT NULL, role TEXT NOT NULL, target_seat TEXT NOT NULL,
		allowlist_json TEXT NOT NULL, allowlist_sha TEXT NOT NULL,
		PRIMARY KEY(run_id, target_stage)
	)`,
}

var migration16 = []string{
	`CREATE TABLE IF NOT EXISTS strict_attempt_policies (
		objective_id TEXT PRIMARY KEY, attempt_tokens INTEGER NOT NULL CHECK(attempt_tokens>0),
		objective_tokens INTEGER NOT NULL CHECK(objective_tokens>0)
	)`,
	`CREATE TABLE IF NOT EXISTS strict_attempt_reservations (
		attempt_id TEXT PRIMARY KEY, card_id TEXT NOT NULL, objective_id TEXT NOT NULL,
		channel TEXT NOT NULL, model TEXT NOT NULL, ceiling INTEGER NOT NULL CHECK(ceiling>0),
		state TEXT NOT NULL CHECK(state IN ('reserved','claimed','settled','unknown','invalid')),
		used INTEGER,
		CHECK ((state='settled' AND used IS NOT NULL AND used>=0 AND used<=ceiling)
		    OR (state<>'settled' AND used IS NULL))
	)`,
	`CREATE INDEX IF NOT EXISTS strict_attempt_reservations_objective ON strict_attempt_reservations(objective_id)`,
	`CREATE TRIGGER IF NOT EXISTS require_strict_attempt_reservation BEFORE INSERT ON attempts
	WHEN EXISTS (SELECT 1 FROM strict_attempt_policies p JOIN cards c ON c.objective_id=p.objective_id WHERE c.id=NEW.card_id)
	AND NOT EXISTS (SELECT 1 FROM strict_attempt_reservations r JOIN cards c ON c.objective_id=r.objective_id
	  WHERE r.attempt_id=NEW.id AND r.card_id=NEW.card_id AND c.id=NEW.card_id AND r.channel=NEW.channel
	    AND r.model=NEW.model AND r.state='reserved')
	BEGIN SELECT RAISE(ABORT,'strict attempt requires a reserved budget'); END`,
}
