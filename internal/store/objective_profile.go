package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/OttoPrua/Cardex/internal/model"
)

const objectiveProfileSet = "objective_profile_set"

// SetObjectiveProfile appends the name, or an empty string to inherit the global setting.
func (s *Store) SetObjectiveProfile(ctx context.Context, objective, name string) error {
	data, err := json.Marshal(name)
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, &model.Event{Entity: "objective:" + objective, Type: objectiveProfileSet, Data: data})
}

func (s *Store) ObjectiveProfile(ctx context.Context, objective string) (string, error) {
	var data []byte
	err := s.q(ctx).QueryRowContext(ctx, `SELECT data FROM events WHERE entity=? AND event_type=?
		ORDER BY rowid DESC LIMIT 1`, "objective:"+objective, objectiveProfileSet).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var name string
	err = json.Unmarshal(data, &name)
	return name, err
}
