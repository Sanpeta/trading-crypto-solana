package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// checkAfter is when the price of a decided token is looked at again. Rejected
// tokens are followed too: that is how we learn if a filter was right.
var checkAfter = []time.Duration{
	time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour,
}

// tolerance is how late a check may be and still count. A "1 minute" price
// taken after 20 minutes would be wrong data, which is worse than none.
func tolerance(after time.Duration) time.Duration {
	return max(30*time.Second, after/10)
}

const maxIDsPerCall = 50

// Prices looks up current USD prices. A mint that has none is left out.
type Prices interface {
	Get(ctx context.Context, mints []string) (map[string]float64, error)
}

// jupiterPrices uses Jupiter's price API. Checked against real PumpSwap swaps:
// it matches what pools pay, including nearly empty ones. The vault balances
// alone don't, because newer pools also count a virtual SOL reserve.
type jupiterPrices struct {
	base, apiKey string
	http         *http.Client
}

func (j *jupiterPrices) Get(ctx context.Context, mints []string) (map[string]float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, j.base+"/price/v3?ids="+strings.Join(mints, ","), nil)
	if err != nil {
		return nil, err
	}
	if j.apiKey != "" {
		req.Header.Set("x-api-key", j.apiKey)
	}
	resp, err := j.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("price API: HTTP %d: %s", resp.StatusCode, body)
	}
	var raw map[string]*struct {
		UsdPrice *float64 `json:"usdPrice"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("price API: %w", err)
	}
	out := map[string]float64{}
	for mint, p := range raw {
		if p != nil && p.UsdPrice != nil {
			out[mint] = *p.UsdPrice
		}
	}
	return out, nil
}

// closeLate settles checks whose moment has passed. "no_price" means the API
// was asked and knew no price; "missed" means nobody was there to ask.
func (s *Store) closeLate(ctx context.Context, now time.Time) error {
	for _, after := range checkAfter {
		if _, err := s.db.Exec(ctx, `UPDATE price_checks SET checked_at = $1, status = CASE WHEN attempts > 0 THEN 'no_price' ELSE 'missed' END
			WHERE status = 'pending' AND after_s = $2 AND due_at < $3`, now, int(after.Seconds()), now.Add(-tolerance(after))); err != nil {
			return err
		}
	}
	return nil
}

// checkPrices looks up every price that is due and returns how many it found.
func (s *Store) checkPrices(ctx context.Context, prices Prices, now time.Time) (int, error) {
	if err := s.closeLate(ctx, now); err != nil {
		return 0, err
	}
	rows, err := s.db.Query(ctx, `SELECT DISTINCT mint FROM price_checks WHERE status = 'pending' AND due_at <= $1`, now)
	if err != nil {
		return 0, err
	}
	var mints []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return 0, err
		}
		mints = append(mints, m)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	found := 0
	for len(mints) > 0 {
		batch := mints[:min(len(mints), maxIDsPerCall)]
		mints = mints[len(batch):]
		got, err := prices.Get(ctx, batch)
		if err != nil {
			return found, err // not an answer: the checks stay as they were
		}
		for _, mint := range batch {
			if price, ok := got[mint]; ok {
				found++
				_, err = s.db.Exec(ctx, `UPDATE price_checks SET status = 'ok', checked_at = $1, price_usd = $2, attempts = attempts + 1
					WHERE status = 'pending' AND mint = $3 AND due_at <= $1`, now, price, mint)
			} else {
				_, err = s.db.Exec(ctx, `UPDATE price_checks SET attempts = attempts + 1
					WHERE status = 'pending' AND mint = $1 AND due_at <= $2`, mint, now)
			}
			if err != nil {
				return found, err
			}
		}
	}
	return found, nil
}

func follow(ctx context.Context, s *Store, prices Prices) {
	for wait := 5 * time.Second; ctx.Err() == nil; sleep(ctx, wait) {
		if _, err := s.checkPrices(ctx, prices, time.Now()); err != nil && ctx.Err() == nil {
			wait = min(wait*2, time.Minute)
			log.Printf("⚠️ prices: %v (retrying in %v)", err, wait)
			continue
		}
		wait = 5 * time.Second
	}
}

// saveMarks copies the value of the open positions, which position-manager
// keeps in Redis and overwrites at every tick.
func saveMarks(ctx context.Context, rdb *redis.Client, s *Store) error {
	mints, err := rdb.SMembers(ctx, "positions").Result()
	if err != nil {
		return err
	}
	for _, mint := range mints {
		h, err := rdb.HGetAll(ctx, "pos:"+mint).Result()
		if err != nil {
			return err
		}
		ts, _ := strconv.ParseInt(h["lastTs"], 10, 64)
		if ts == 0 {
			continue // not priced yet
		}
		m := Mark{Mint: mint, Ts: time.Unix(ts, 0)}
		m.Usd, _ = strconv.ParseFloat(h["lastUsd"], 64)
		m.PnlPct, _ = strconv.ParseFloat(h["lastPnlPct"], 64)
		m.DryRun, _ = strconv.ParseBool(h["dryRun"])
		if err := s.SaveMark(ctx, m); err != nil {
			return err
		}
	}
	return nil
}
