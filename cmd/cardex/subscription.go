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
	"time"

	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

func channelImportUsage(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel import-usage", "import one explicitly authorized CodexBar usage snapshot; never reads credentials or starts a collector", "--id --provider --input", stdout, stderr)
	id := fs.String("id", "", "target channel (shares usage with its source_group)")
	provider := fs.String("provider", "", "antigravity, claude, codex, cursor, gemini, grok, kimi, or minimax")
	input := fs.String("input", "", "CodexBar JSON file, or - for stdin; required")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if *id == "" || *provider == "" || *input == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "--id, --provider and --input are required")
		return 2
	}
	r := os.Stdin
	if *input != "-" {
		f, err := os.Open(*input)
		if err != nil {
			fmt.Fprintln(stderr, "cannot open CodexBar usage input")
			return 1
		}
		defer f.Close()
		r = f
	}
	dir, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	maxAge := loop.LoadConfig(dir).SubscriptionRouting.MaxAge
	s, err := quota.ParseCodexBarWithAge(r, *provider, time.Now(), maxAge)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	err = db.WithWriteTx(context.Background(), func(ctx context.Context) error {
		ch, err := db.GetChannel(ctx, *id)
		if err != nil {
			return fmt.Errorf("target channel not found: %w", err)
		}
		now := time.Now()
		saved, err := quota.SaveCollectedSubscription(dir, ch.SourceGroup, ch.ID, s, now, maxAge)
		if err != nil {
			return err
		}
		if saved {
			if err := quota.ObserveSnapshotExhaustion(dir, ch, s, now, maxAge); err != nil {
				return err
			}
		}
		stored, err := quota.ReadSubscriptionWithAge(dir, ch.SourceGroup, ch.ID, now, maxAge)
		if stored != nil {
			s = *stored
		}
		return err
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, s, fmt.Sprintf("%s\t%s\t%s", *id, s.Provider, s.State))
}

const confirmUsageParams = "--id <channel> --provider <provider> | --id <channel> --revoke | --list [--json]"

func isChannelSubscriptionRecord(args []string) bool {
	return len(args) > 1 && args[0] == "channel" && (args[1] == "confirm-usage" || args[1] == "clear-redline-hold" || args[1] == "clear-exhaustion-pool")
}

func channelClearExhaustionPool(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel clear-exhaustion-pool", "clear the exhaustion state for the channel's subscription pool", "--id <channel> [--json]", stdout, stderr)
	id := fs.String("id", "", "channel identifying the pool")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if *id == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "channel clear-exhaustion-pool requires --id <channel>")
		return 2
	}
	dir, err := resolveHome(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	var pool quota.ExhaustionPool
	err = db.WithWriteTx(context.Background(), func(ctx context.Context) error {
		ch, err := db.GetChannel(ctx, *id)
		if err != nil {
			return err
		}
		pool = quota.PoolForChannel(dir, ch)
		if pool.Provider == "grok" {
			channels, err := db.ListChannels(ctx)
			if err != nil {
				return err
			}
			for _, item := range channels {
				if quota.PoolForChannel(dir, item) == pool {
					if err := quota.ClearGrokExhaustion(dir, item.ID); err != nil {
						return err
					}
				}
			}
		}
		return quota.ClearExhaustionPool(dir, pool, time.Now())
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, map[string]string{"provider": pool.Provider, "key": pool.Key, "status": "cleared"}, pool.Key+"\tcleared")
}

func channelClearRedlineHold(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel clear-redline-hold", "remove the persisted subscription hold; a fresh snapshot can still trigger the redline", "--id <channel> [--json]", stdout, stderr)
	id := fs.String("id", "", "target channel (shares hold with its source_group)")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if *id == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "channel clear-redline-hold requires --id <channel>")
		return 2
	}
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var ch model.Channel
	var readErr error
	err = store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
		ch, readErr = db.GetChannel(context.Background(), *id)
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
		fmt.Fprintln(stderr, readErr)
		return 1
	}
	if ch.ID == "" {
		fmt.Fprintln(stderr, "target channel not found")
		return 1
	}
	key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
	if err := quota.DeleteRedlineHold(dir, key); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := quota.ClearGrokExhaustion(dir, ch.ID); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return emit(stdout, asJSON, map[string]string{"key": key, "status": "cleared"}, key+"\tcleared")
}

func channelConfirmUsage(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("channel confirm-usage", "confirm, revoke, or list explicitly imported subscription mappings", confirmUsageParams, stdout, stderr)
	id := fs.String("id", "", "target channel (shares confirmation with its source_group)")
	provider := fs.String("provider", "", "provider of the imported snapshot")
	revoke := fs.Bool("revoke", false, "remove the mapping confirmation, not the snapshot")
	list := fs.Bool("list", false, "list confirmations and all channels sharing each key")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	if fs.NArg() != 0 || (*list && (flagSeen(fs, "id") || flagSeen(fs, "provider") || flagSeen(fs, "revoke"))) ||
		(!*list && (*id == "" || (*revoke && flagSeen(fs, "provider")) || (!*revoke && *provider == ""))) {
		fmt.Fprintln(stderr, "channel confirm-usage", confirmUsageParams)
		return 2
	}
	if !*list && !*revoke && !quota.IsSubscriptionProvider(*provider) {
		fmt.Fprintln(stderr, "unknown subscription provider")
		return 1
	}
	dir, err := homePath(home)
	if err == nil {
		err = homeguard.Check(dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var channels []model.Channel
	var readErr error
	ctx := context.Background()
	if *list {
		err = store.Inspect(filepath.Join(dir, "cardex.db"), func(db *store.Store) {
			channels, readErr = db.ListChannels(ctx)
		})
		if err != nil && !os.IsNotExist(err) {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if readErr != nil {
			fmt.Fprintln(stderr, readErr)
			return 1
		}
		return listUsageConfirmations(dir, channels, asJSON, stdout, stderr)
	}
	db, err := openStore(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	var m quota.MappingConfirmation
	var key string
	maxAge := loop.LoadConfig(dir).SubscriptionRouting.MaxAge
	err = db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, *id)
		if err != nil {
			return fmt.Errorf("target channel not found: %w", err)
		}
		key = quota.SubscriptionKey(ch.SourceGroup, ch.ID)
		if *revoke {
			return quota.RevokeMappingConfirmation(dir, ch)
		}
		now := time.Now().UTC()
		snapshot, err := quota.ReadSubscriptionWithAge(dir, ch.SourceGroup, ch.ID, now, maxAge)
		if err != nil || snapshot == nil || snapshot.Provider != *provider {
			return errors.New("no readable snapshot for the requested provider; run channel import-usage first")
		}
		m, err = quota.SaveMappingConfirmation(dir, ch, *provider, now)
		if err != nil {
			return err
		}
		return quota.ObserveSnapshotExhaustion(dir, ch, *snapshot, now, maxAge)
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *revoke {
		return emit(stdout, asJSON, map[string]string{"key": key, "status": "revoked"}, key+"\trevoked")
	}
	return emit(stdout, asJSON, m, m.Key+"\t"+m.Provider+"\t"+m.ConfirmedAt.Format(time.RFC3339Nano))
}

func listUsageConfirmations(dir string, channels []model.Channel, asJSON bool, stdout, stderr io.Writer) int {
	mappings, err := quota.ListMappingConfirmations(dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	byKey := make(map[string][]string)
	for _, ch := range channels {
		key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
		byKey[key] = append(byKey[key], ch.ID)
	}
	type item struct {
		quota.MappingConfirmation
		Channels []string `json:"channels"`
	}
	items := make([]item, 0, len(mappings))
	for _, m := range mappings {
		ids := byKey[m.Key]
		if ids == nil {
			ids = []string{}
		}
		items = append(items, item{m, ids})
	}
	if asJSON {
		return writeJSON(stdout, items)
	}
	for _, entry := range items {
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", entry.Key, entry.Provider, entry.ConfirmedAt.Format(time.RFC3339Nano), strings.Join(entry.Channels, ","))
	}
	return 0
}
