package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Store writes everything the recorder sees to Postgres.
type Store struct{ db *pgxpool.Pool }

// migrationLock keeps two recorders from migrating at the same time.
const migrationLock = 7_317_001

// Migrate applies the migrations that this database doesn't have yet, all in
// one transaction. Files are named <number>_<what>.sql and never edited after
// a release.
func (s *Store) Migrate(ctx context.Context) error {
	files, err := fs.Glob(migrationFiles, "migrations/*.sql") // sorted by name
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		for _, name := range files {
			tag, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1) ON CONFLICT DO NOTHING`, name)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			sql, err := migrationFiles.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	})
}

// errBadMessage marks a message that can never be stored. Retrying it would
// block everything behind it.
var errBadMessage = errors.New("message can't be stored")

// permanent reports whether retrying can't help: the message is malformed, or
// Postgres refuses its contents (class 22: data exception, 23: constraint).
func permanent(err error) bool {
	if errors.Is(err, errBadMessage) {
		return true
	}
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code[:2] == "22" || pg.Code[:2] == "23")
}

func decode(payload string, into any) error {
	if err := json.Unmarshal([]byte(payload), into); err != nil {
		return fmt.Errorf("%w: %v", errBadMessage, err)
	}
	return nil
}

// orNull stores an empty string as NULL.
func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

var digits = regexp.MustCompile(`^\d+$`)

// amountOrNull accepts token amounts in base units, which overflow int64.
func amountOrNull(s string) any {
	if !digits.MatchString(s) {
		return nil
	}
	return s
}

func (s *Store) SaveSignal(ctx context.Context, id, payload string) error {
	var m struct{ Mint, Sig, Source string }
	if err := json.Unmarshal([]byte(payload), &m); err != nil {
		m.Mint = payload // a bare mint is a valid signal
	}
	if m.Mint == "" {
		return fmt.Errorf("%w: no mint", errBadMessage)
	}
	_, err := s.db.Exec(ctx, `INSERT INTO tokens (mint, first_seen, source, sig) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
		m.Mint, streamTime(id), orNull(m.Source), orNull(m.Sig))
	return err
}

func (s *Store) SaveDecision(ctx context.Context, id, payload string) error {
	var d struct {
		Mint, Sig, Source string
		Pass              bool
		Score             int
		Profile           string
		BlockedBy         []string        `json:"blocked_by"`
		Reasons           json.RawMessage `json:"reasons"`
		Metrics           json.RawMessage `json:"metrics"`
	}
	if err := decode(payload, &d); err != nil {
		return err
	}
	if d.Mint == "" {
		return fmt.Errorf("%w: no mint", errBadMessage)
	}
	if len(d.Reasons) == 0 {
		d.Reasons = json.RawMessage(`[]`)
	}
	if len(d.Metrics) == 0 {
		d.Metrics = json.RawMessage(`{}`)
	}
	if d.BlockedBy == nil {
		d.BlockedBy = []string{}
	}
	var metrics struct {
		PriceUsd *float64 `json:"price_usd"`
	}
	_ = json.Unmarshal(d.Metrics, &metrics)

	at := streamTime(id)
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO decisions (stream_id, ts, mint, source, sig, pass, score, blocked_by, reasons, metrics, price_usd, profile)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT DO NOTHING`,
			id, at, d.Mint, orNull(d.Source), orNull(d.Sig), d.Pass, d.Score, d.BlockedBy, d.Reasons, d.Metrics, metrics.PriceUsd, orNull(d.Profile))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		for _, after := range checkAfter {
			if _, err := tx.Exec(ctx, `INSERT INTO price_checks (decision_id, after_s, mint, due_at) VALUES ($1,$2,$3,$4)`,
				id, int(after.Seconds()), d.Mint, at.Add(after)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) SaveFill(ctx context.Context, id, payload string) error {
	var f struct {
		Action, Mint, Signature string
		InAmount, OutAmount     string
		InUsdValue, OutUsdValue float64
		DryRun, Unconfirmed     bool
		Reason, Profile         string
	}
	if err := decode(payload, &f); err != nil {
		return err
	}
	if f.Mint == "" || (f.Action != "BUY" && f.Action != "SELL") {
		return fmt.Errorf("%w: action %q, mint %q", errBadMessage, f.Action, f.Mint)
	}
	_, err := s.db.Exec(ctx, `INSERT INTO trades (stream_id, ts, action, mint, in_amount, out_amount, in_usd, out_usd, signature, dry_run, unconfirmed, reason, profile)
		VALUES ($1,$2,$3,$4,$5::numeric,$6::numeric,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT DO NOTHING`,
		id, streamTime(id), f.Action, f.Mint, amountOrNull(f.InAmount), amountOrNull(f.OutAmount), f.InUsdValue, f.OutUsdValue,
		orNull(f.Signature), f.DryRun, f.Unconfirmed, orNull(f.Reason), orNull(f.Profile))
	return err
}

func (s *Store) SaveError(ctx context.Context, id, payload string) error {
	var e struct {
		Action, Mint, Stage, Status, Error, Signature string
		Code                                          *int
	}
	if err := decode(payload, &e); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `INSERT INTO trade_errors (stream_id, ts, action, mint, stage, status, code, error, signature)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`,
		id, streamTime(id), orNull(e.Action), orNull(e.Mint), orNull(e.Stage), orNull(e.Status), e.Code, orNull(e.Error), orNull(e.Signature))
	return err
}

// Mark is the value of an open position at a moment.
type Mark struct {
	Mint        string
	Ts          time.Time
	Usd, PnlPct float64
	DryRun      bool
}

func (s *Store) SaveMark(ctx context.Context, m Mark) error {
	_, err := s.db.Exec(ctx, `INSERT INTO price_marks (mint, ts, usd, pnl_pct, dry_run) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
		m.Mint, m.Ts, m.Usd, m.PnlPct, m.DryRun)
	return err
}

// streamTime is when a message entered its stream: ids are "<unix ms>-<n>".
func streamTime(id string) time.Time {
	for i := range id {
		if id[i] == '-' {
			id = id[:i]
			break
		}
	}
	ms, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return time.Now()
	}
	return time.UnixMilli(ms)
}
