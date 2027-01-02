// Command dashboard serves a read-only, live web view of the trading pipeline:
// risk decisions, fills, errors and open positions, streamed over SSE.
//
// It never publishes to Redis and has no trading controls.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

//go:embed web
var webFS embed.FS

// Event is one item of the live feed.
type Event struct {
	Type string          `json:"type"` // decision | fill | error | positions | status
	Ts   int64           `json:"ts"`   // unix millis (receive time)
	Data json.RawMessage `json:"data"`
}

// PositionView is an open position as stored by position-manager.
type PositionView struct {
	Mint       string   `json:"mint"`
	Amount     string   `json:"amount"`
	EntryUsd   float64  `json:"entryUsd"`
	EntryTs    int64    `json:"entryTs"`
	PeakPnlPct float64  `json:"peakPnlPct"`
	LastUsd    *float64 `json:"lastUsd,omitempty"`
	LastPnlPct *float64 `json:"lastPnlPct,omitempty"`
	LastTs     int64    `json:"lastTs,omitempty"`
	DryRun     bool     `json:"dryRun"`
	// Partial sales: how much of the original amount, and for how much.
	SoldPct     float64 `json:"soldPct,omitempty"`
	RealizedUsd float64 `json:"realizedUsd,omitempty"`
}

// Hub keeps a ring buffer of recent events and fans them out to SSE clients.
type Hub struct {
	mu        sync.RWMutex
	buf       []Event
	max       int
	positions []PositionView
	clients   map[chan Event]struct{}
}

func NewHub(max int) *Hub {
	return &Hub{max: max, clients: map[chan Event]struct{}{}, positions: []PositionView{}}
}

// Add stores a feed event and broadcasts it.
func (h *Hub) Add(e Event) {
	h.mu.Lock()
	h.buf = append(h.buf, e)
	if len(h.buf) > h.max {
		h.buf = h.buf[len(h.buf)-h.max:]
	}
	h.mu.Unlock()
	h.broadcast(e)
}

// SetPositions replaces the positions snapshot and broadcasts it.
func (h *Hub) SetPositions(ps []PositionView) {
	data, _ := json.Marshal(ps)
	h.mu.Lock()
	h.positions = ps
	h.mu.Unlock()
	h.broadcast(Event{Type: "positions", Ts: time.Now().UnixMilli(), Data: data})
}

// Snapshot returns a copy of the buffered events and current positions.
func (h *Hub) Snapshot() ([]Event, []PositionView) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]Event{}, h.buf...), append([]PositionView{}, h.positions...)
}

func (h *Hub) broadcast(e Event) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		select {
		case c <- e:
		default: // slow client: drop rather than block the pipeline
		}
	}
}

func (h *Hub) subscribe() chan Event {
	c := make(chan Event, 256)
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *Hub) unsubscribe(c chan Event) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func getEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key))); err == nil {
		return v
	}
	return def
}

// newRedis accepts a redis:// URL or a plain host:port (same as position-manager).
func newRedis(addr, pass string, db int) (*redis.Client, error) {
	opt, err := redis.ParseURL(addr)
	if err != nil {
		opt = &redis.Options{Addr: addr}
	}
	if pass != "" {
		opt.Password = pass
	}
	opt.DB = db
	rdb := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return rdb, rdb.Ping(ctx).Err()
}

func main() {
	redisAddr := getEnv("REDIS_ADDR", "redis://localhost:6379")
	listen := getEnv("LISTEN_ADDR", ":8080")
	poll := time.Duration(getEnvInt("POSITIONS_POLL_SECONDS", 2)) * time.Second

	channels := map[string]string{
		getEnv("TRADE_DECISIONS_CHANNEL", "trade_decisions"): "decision",
		getEnv("TRADE_FILLS_CHANNEL", "trade_fills"):         "fill",
		getEnv("TRADE_ERRORS_CHANNEL", "trade_errors"):       "error",
	}

	rdb, err := newRedis(redisAddr, getEnv("REDIS_PASSWORD", ""), getEnvInt("REDIS_DB", 0))
	if err != nil {
		log.Fatalf("redis: %v", err)
	}

	hub := NewHub(getEnvInt("EVENT_BUFFER", 200))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go consume(ctx, rdb, channels, hub, int64(getEnvInt("EVENT_BUFFER", 200)))
	go pollPositions(ctx, rdb, hub, poll)

	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /events", sseHandler(hub))
	mux.HandleFunc("GET /api/positions", func(w http.ResponseWriter, r *http.Request) {
		_, ps := hub.Snapshot()
		writeJSON(w, ps)
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		evs, _ := hub.Snapshot()
		writeJSON(w, evs)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := rdb.Ping(r.Context()).Err(); err != nil {
			http.Error(w, "redis: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})

	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("📊 dashboard listening on %s (read-only)", listen)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// consume replays recent history from each stream (so a restarted dashboard
// still shows what happened) and then follows the streams with XREAD. It is a
// pure observer: no consumer group, nothing is acknowledged or removed.
func consume(ctx context.Context, rdb *redis.Client, channels map[string]string, hub *Hub, history int64) {
	names := make([]string, 0, len(channels))
	for ch := range channels {
		names = append(names, ch)
	}
	sort.Strings(names)

	last := map[string]string{}
	var backlog []redis.XMessage
	for _, ch := range names {
		last[ch] = "$"
		msgs, err := rdb.XRevRangeN(ctx, ch, "+", "-", history).Result()
		if err != nil {
			continue
		}
		if len(msgs) > 0 {
			last[ch] = msgs[0].ID
		}
		for _, m := range msgs {
			m.Values["_stream"] = ch
			backlog = append(backlog, m)
		}
	}
	sort.Slice(backlog, func(i, j int) bool { return idLess(backlog[i].ID, backlog[j].ID) })
	for _, m := range backlog {
		ch, _ := m.Values["_stream"].(string)
		hub.Add(fromStream(channels[ch], m))
	}
	log.Printf("👂 following %v (replayed %d events)", names, len(backlog))

	for ctx.Err() == nil {
		args := make([]string, 0, 2*len(names))
		args = append(args, names...)
		for _, ch := range names {
			args = append(args, last[ch])
		}
		res, err := rdb.XRead(ctx, &redis.XReadArgs{Streams: args, Block: 5 * time.Second, Count: 100}).Result()
		if err != nil {
			if err != redis.Nil && ctx.Err() == nil {
				log.Printf("⚠️ XREAD: %v", err)
				time.Sleep(time.Second)
			}
			continue
		}
		for _, st := range res {
			for _, m := range st.Messages {
				last[st.Stream] = m.ID
				hub.Add(fromStream(channels[st.Stream], m))
			}
		}
	}
}

// fromStream builds a feed event; Ts comes from the stream ID (add time).
func fromStream(kind string, m redis.XMessage) Event {
	payload, _ := m.Values["data"].(string)
	return toEvent(kind, payload, StreamMsg{ID: m.ID}.AddedAt())
}

// idLess orders stream IDs ("ms-seq") chronologically.
func idLess(a, b string) bool {
	am, as := splitID(a)
	bm, bs := splitID(b)
	if am != bm {
		return am < bm
	}
	return as < bs
}

func splitID(id string) (int64, int64) {
	p := strings.SplitN(id, "-", 2)
	ms, _ := strconv.ParseInt(p[0], 10, 64)
	var seq int64
	if len(p) == 2 {
		seq, _ = strconv.ParseInt(p[1], 10, 64)
	}
	return ms, seq
}

// toEvent wraps a channel payload. Non-JSON payloads become JSON strings.
func toEvent(kind, payload string, now time.Time) Event {
	data := json.RawMessage(payload)
	if !json.Valid(data) {
		data, _ = json.Marshal(payload)
	}
	return Event{Type: kind, Ts: now.UnixMilli(), Data: data}
}

func pollPositions(ctx context.Context, rdb *redis.Client, hub *Hub, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if ps, err := loadPositions(ctx, rdb); err == nil {
			hub.SetPositions(ps)
		}
		if n, err := rdb.Exists(ctx, "control:paused").Result(); err == nil {
			// both are kept alive by the executor, and gone when it stops
			mode, _ := rdb.Get(ctx, "executor:mode").Result()
			profile, _ := rdb.Get(ctx, "executor:profile").Result()
			data, _ := json.Marshal(map[string]any{"paused": n > 0, "mode": mode, "profile": profile})
			hub.broadcast(Event{Type: "status", Ts: time.Now().UnixMilli(), Data: data})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func loadPositions(ctx context.Context, rdb *redis.Client) ([]PositionView, error) {
	mints, err := rdb.SMembers(ctx, "positions").Result()
	if err != nil {
		return nil, err
	}
	out := make([]PositionView, 0, len(mints))
	for _, mint := range mints {
		h, err := rdb.HGetAll(ctx, "pos:"+mint).Result()
		if err != nil || len(h) == 0 {
			continue
		}
		out = append(out, positionFromHash(mint, h))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EntryTs > out[j].EntryTs })
	return out, nil
}

func positionFromHash(mint string, h map[string]string) PositionView {
	f := func(k string) float64 { v, _ := strconv.ParseFloat(h[k], 64); return v }
	i := func(k string) int64 { v, _ := strconv.ParseInt(h[k], 10, 64); return v }
	opt := func(k string) *float64 {
		if _, ok := h[k]; !ok {
			return nil
		}
		v := f(k)
		return &v
	}
	dry, _ := strconv.ParseBool(h["dryRun"])
	sold := 0.0
	if initial := f("initialAmount"); initial > 0 {
		sold = max(0, 1-f("amount")/initial)
	}
	return PositionView{
		Mint:       mint,
		Amount:     h["amount"],
		EntryUsd:   f("entryUsd"),
		EntryTs:    i("entryTs"),
		PeakPnlPct: f("peakPnlPct"),
		LastUsd:    opt("lastUsd"),
		LastPnlPct: opt("lastPnlPct"),
		LastTs:     i("lastTs"),
		DryRun:     dry,

		SoldPct:     sold,
		RealizedUsd: f("realizedUsd"),
	}
}

func sseHandler(hub *Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		c := hub.subscribe()
		defer hub.unsubscribe(c)

		// replay: positions snapshot first, then buffered events
		evs, ps := hub.Snapshot()
		posData, _ := json.Marshal(ps)
		writeSSE(w, Event{Type: "positions", Ts: time.Now().UnixMilli(), Data: posData})
		for _, e := range evs {
			writeSSE(w, e)
		}
		flusher.Flush()

		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case e := <-c:
				writeSSE(w, e)
				flusher.Flush()
			case <-keepalive.C:
				fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
			}
		}
	}
}

func writeSSE(w http.ResponseWriter, e Event) {
	b, _ := json.Marshal(e)
	fmt.Fprintf(w, "data: %s\n\n", b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
