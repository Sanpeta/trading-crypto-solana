package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	pausedKey = "control:paused"
	modeKey   = "executor:mode" // "dry" or "live", gone when the executor is

	// After this long, an alert says nothing about what the token is now.
	buyWindow = 5 * time.Minute
	// Commands older than this were sent while the bot was away. Selling now
	// because someone tapped a button an hour ago would be a bad surprise.
	lateAfter = time.Minute
	// Alerts about the same problem are not repeated for this long.
	quietFor = 10 * time.Minute
)

type Bot struct {
	tg       *Telegram
	rdb      *redis.Client
	streams  *Streams
	signalCh string
	chat     int64          // where alerts go, 0 = not set up yet
	allowed  map[int64]bool // who may use commands and buttons
	now      func() time.Time

	mu     sync.Mutex
	quiet  map[string]time.Time // problem -> last alert
	manual map[string]time.Time // mint -> last order sent from here
}

// --- people -> bot ---

// Listen handles commands and buttons until ctx ends.
func (b *Bot) Listen(ctx context.Context) {
	offset, lastOK := int64(0), time.Time{} // what was sent before we started is late too
	for ctx.Err() == nil {
		// Late updates are the ones already waiting: take them without waiting
		// for more, so that whatever comes next is on time.
		late, wait := b.now().Sub(lastOK) > lateAfter, 30*time.Second
		if late {
			wait = 0
		}
		updates, err := b.tg.Updates(ctx, offset, wait)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("⚠️ %v", err)
				sleep(ctx, pauseFor(err))
			}
			continue
		}
		if !late || len(updates) == 0 {
			lastOK = b.now()
		}
		for _, u := range updates {
			offset = u.ID + 1
			b.handle(ctx, u, late)
		}
	}
}

func pauseFor(err error) time.Duration {
	var refused *apiError
	if errors.As(err, &refused) {
		if refused.Code == 409 || refused.Code == 401 || refused.Code == 404 {
			return 30 * time.Second // another bot with this token, or a wrong one
		}
		return max(refused.RetryAfter, 3*time.Second)
	}
	return 3 * time.Second
}

func (b *Bot) handle(ctx context.Context, u Update, late bool) {
	switch {
	case u.Callback != nil:
		b.onTap(ctx, u.Callback, late)
	case u.Message != nil && u.Message.From != nil && strings.HasPrefix(u.Message.Text, "/"):
		b.onCommand(ctx, u.Message, late)
	}
}

func (b *Bot) onCommand(ctx context.Context, m *Message, late bool) {
	command, _, _ := strings.Cut(strings.Fields(m.Text)[0], "@") // /status@my_bot in groups
	if b.chat == 0 {
		// Setting up: the person needs to learn their id.
		if m.Chat.Type == "private" {
			b.reply(ctx, m, fmt.Sprintf("Your chat id is <code>%d</code>. Put it in <code>notifier/.env</code> as TELEGRAM_CHAT_ID and restart the notifier.", m.Chat.ID), nil)
		}
		return
	}
	if !b.allowed[m.From.ID] {
		log.Printf("🚫 %s from %d ignored: not in TELEGRAM_ALLOWED_USERS", command, m.From.ID)
		return
	}
	// Stopping is the only thing worth doing late.
	if late && command != "/pause" {
		log.Printf("⏭️ %s ignored: sent while the bot was away", command)
		return
	}

	switch command {
	case "/start", "/help":
		b.reply(ctx, m, helpText, nil)
	case "/status":
		b.reply(ctx, m, b.status(ctx), nil)
	case "/positions":
		b.positions(ctx, m)
	case "/pnl":
		b.pnl(ctx, m)
	case "/pause":
		if err := b.rdb.Set(ctx, pausedKey, 1, 0).Err(); err != nil {
			b.reply(ctx, m, "❌ NOT paused: "+esc(err.Error()), nil)
			return
		}
		b.reply(ctx, m, "⏸ Buying is paused. Open positions are still managed and sold.\n/resume to buy again.", nil)
	case "/resume":
		if err := b.rdb.Del(ctx, pausedKey).Err(); err != nil {
			b.reply(ctx, m, "❌ not resumed: "+esc(err.Error()), nil)
			return
		}
		b.reply(ctx, m, "▶️ Buying again.", nil)
	default:
		b.reply(ctx, m, "I don't know that one.\n\n"+helpText, nil)
	}
}

const helpText = `/status what is running, and how
/positions open positions, with buttons to sell
/pnl result of the last 24 hours
/pause stop buying
/resume buy again`

func (b *Bot) reply(ctx context.Context, m *Message, text string, buttons Keyboard) {
	b.send(ctx, m.Chat.ID, text, buttons)
}

func (b *Bot) send(ctx context.Context, chat int64, text string, buttons Keyboard) {
	if err := b.tg.Send(ctx, chat, text, buttons); err != nil && ctx.Err() == nil {
		log.Printf("⚠️ message not sent: %v", err)
	}
}

// Buttons. In live mode the first tap only asks, and the same letter in
// capitals does it.
func buyButtons(mint string) Keyboard { return Keyboard{{{"🟢 Buy", "b:" + mint}}} }

func sellButtons(mint string) Keyboard {
	return Keyboard{{{"Sell 50%", "h:" + mint}, {"Sell all", "a:" + mint}}}
}

func confirmButtons(action, mint string) Keyboard {
	text := map[string]string{"b": "✅ Yes, buy with real money", "h": "✅ Yes, sell 50%", "a": "✅ Yes, sell all"}[action]
	return Keyboard{{{text, strings.ToUpper(action) + ":" + mint}}, {{"Cancel", "x" + action + ":" + mint}}}
}

func (b *Bot) onTap(ctx context.Context, c *Callback, late bool) {
	answer := func(text string) {
		if err := b.tg.Answer(ctx, c.ID, text); err != nil && ctx.Err() == nil {
			log.Printf("⚠️ %v", err)
		}
	}
	setButtons := func(k Keyboard) {
		if c.Message == nil {
			return
		}
		if err := b.tg.SetButtons(ctx, c.Message, k); err != nil && ctx.Err() == nil {
			log.Printf("⚠️ %v", err)
		}
	}
	action, mint, _ := strings.Cut(c.Data, ":")
	if !b.allowed[c.From.ID] {
		log.Printf("🚫 tap %q from %d ignored: not in TELEGRAM_ALLOWED_USERS", c.Data, c.From.ID)
		answer("You are not allowed to do this.")
		return
	}
	if late || c.Message == nil {
		answer("This tap came too late and was ignored. Try again.")
		return
	}

	switch action {
	case "xb":
		setButtons(buyButtons(mint))
		answer("Cancelled")
		return
	case "xh", "xa":
		setButtons(sellButtons(mint))
		answer("Cancelled")
		return
	case "b", "B", "h", "H", "a", "A":
	default:
		answer("")
		return
	}

	mode, err := b.rdb.Get(ctx, modeKey).Result()
	if err != nil {
		answer("The executor is not running, so nothing was done.")
		return
	}
	kind := strings.ToLower(action)
	buying := kind == "b"
	if buying && b.now().Sub(time.Unix(c.Message.Date, 0)) > buyWindow {
		setButtons(nil)
		answer(fmt.Sprintf("This alert is more than %s old: the token has changed since.", span(buyWindow)))
		return
	}
	real := mode != "dry"
	var pos *Position
	if !buying {
		if pos, err = b.position(ctx, mint); err != nil {
			answer("Could not read the position: try again.")
			return
		}
		if pos == nil {
			setButtons(nil)
			answer("This position is no longer open.")
			return
		}
		if !pos.DryRun && !real {
			answer("This is a real position and the executor is in paper mode: it can't be sold now.")
			return
		}
		real = !pos.DryRun // a paper position costs nothing, whatever the mode
	}
	if real && action == kind {
		setButtons(confirmButtons(kind, mint))
		answer("This is real money. Confirm?")
		return
	}

	signal := map[string]any{"action": "BUY", "mint": mint, "reason": "manual", "source": "telegram"}
	if !buying {
		amount := part(pos.Amount, map[string]int64{"h": 50, "a": 100}[kind])
		if amount == "0" {
			answer("There is nothing to sell.")
			return
		}
		signal["action"], signal["amount"], signal["dryRun"] = "SELL", amount, pos.DryRun
		// Same id as position-manager would use for the tokens held now: a second
		// tap, or a stop loss at the same moment, can't sell twice.
		signal["id"] = fmt.Sprintf("%s:%d:%s", mint, pos.EntryTs, pos.Amount)
	}
	b.mu.Lock()
	b.manual[mint] = b.now()
	b.mu.Unlock()
	payload, _ := json.Marshal(signal)
	if err := b.streams.Publish(ctx, b.signalCh, string(payload)); err != nil {
		answer("The order was not sent: " + err.Error())
		return
	}
	log.Printf("👆 %s %s sent by %d", signal["action"], mint, c.From.ID)
	setButtons(nil)
	answer("Order sent")
}

// --- bot -> people ---

// token is how messages call a mint. Names come with the decision, and are
// remembered for the messages that follow.
func (b *Bot) token(ctx context.Context, mint string) string {
	h, _ := b.rdb.HGetAll(ctx, "notifier:token:"+mint).Result()
	return label(h["name"], h["symbol"], mint)
}

func (b *Bot) OnDecision(ctx context.Context, m StreamMsg) {
	d, ok := decode[Decision](m.Payload)
	if !ok || !d.Pass || d.Mint == "" || b.old(m) {
		return
	}
	key := "notifier:token:" + d.Mint
	_ = b.rdb.HSet(ctx, key, "name", d.Metrics.Name, "symbol", d.Metrics.Symbol).Err()
	_ = b.rdb.Expire(ctx, key, 7*24*time.Hour).Err()

	// When the bot buys by itself, the message worth reading is the purchase.
	if d.AutoBuy == nil || *d.AutoBuy {
		return
	}
	b.send(ctx, b.chat, approvedText(d, label(d.Metrics.Name, d.Metrics.Symbol, d.Mint)), buyButtons(d.Mint))
}

func (b *Bot) OnFill(ctx context.Context, m StreamMsg) {
	f, ok := decode[Fill](m.Payload)
	if !ok || f.Mint == "" {
		return
	}
	key := "notifier:cost:" + f.Mint
	switch strings.ToUpper(f.Action) {
	case "BUY":
		// The position may be gone by the time its sale is announced.
		_ = b.rdb.HSet(ctx, key, "usd", f.InUsdValue, "tokens", f.OutAmount).Err()
		_ = b.rdb.Expire(ctx, key, 7*24*time.Hour).Err()
		if !b.old(m) {
			b.send(ctx, b.chat, boughtText(f, b.token(ctx, f.Mint)), sellButtons(f.Mint))
		}
	case "SELL":
		if b.old(m) {
			return
		}
		h, _ := b.rdb.HGetAll(ctx, key).Result()
		cost, _ := strconv.ParseFloat(h["usd"], 64)
		sold := min(ratio(f.InAmount, h["tokens"]), 1)
		b.send(ctx, b.chat, soldText(f, b.token(ctx, f.Mint), cost*sold, sold), nil)
	}
}

func (b *Bot) OnError(ctx context.Context, m StreamMsg) {
	e, ok := decode[TradeError](m.Payload)
	if !ok || e.Mint == "" || b.old(m) || !b.worthTelling(e) {
		return
	}
	b.send(ctx, b.chat, errorText(e, b.token(ctx, e.Mint)), nil)
}

// worthTelling keeps the chat readable. An order sent from here always gets an
// answer. Of the automatic ones, a failed BUY costs nothing and is left out,
// unless nobody knows how it ended; the rest is said once in a while.
func (b *Bot) worthTelling(e TradeError) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if sent, ok := b.manual[e.Mint]; ok && now.Sub(sent) < 3*time.Minute {
		return true
	}
	problem := e.Stage + ":" + e.Status
	switch {
	case e.Stage == "guard" && (e.Status == "daily_spend" || e.Status == "daily_loss" || e.Status == "unavailable"):
	case strings.EqualFold(e.Action, "SELL"), e.Status == "unknown":
		problem += ":" + e.Mint
	default:
		return false
	}
	if last, ok := b.quiet[problem]; ok && now.Sub(last) < quietFor {
		return false
	}
	for k, at := range b.quiet {
		if now.Sub(at) >= quietFor {
			delete(b.quiet, k)
		}
	}
	b.quiet[problem] = now
	return true
}

// old reports messages from while the bot was away. They are still in the
// dashboard and in the database.
func (b *Bot) old(m StreamMsg) bool { return m.Age(b.now()) > 10*time.Minute }

// --- state ---

func (b *Bot) status(ctx context.Context) string {
	var lines []string
	switch mode, err := b.rdb.Get(ctx, modeKey).Result(); {
	case errors.Is(err, redis.Nil):
		lines = append(lines, "🔌 The executor is not running: nothing is bought or sold")
	case err != nil:
		return "❌ Redis doesn't answer: " + esc(err.Error())
	case mode == "dry":
		lines = append(lines, "🧪 <b>PAPER</b>: trades are simulated")
	default:
		lines = append(lines, "💵 <b>LIVE</b>: trading real money")
	}
	if profile, _ := b.rdb.Get(ctx, "executor:profile").Result(); profile != "" {
		lines = append(lines, "⚙️ Profile: "+esc(profile))
	}
	if n, _ := b.rdb.Exists(ctx, pausedKey).Result(); n > 0 {
		lines = append(lines, "⏸ Buying is paused (/resume)")
	}
	open, _ := b.rdb.SCard(ctx, "positions").Result()
	lines = append(lines, fmt.Sprintf("📌 Open positions: %d", open))
	if last, _ := b.rdb.XRevRangeN(ctx, "trade_decisions", "+", "-", 1).Result(); len(last) > 0 {
		lines = append(lines, fmt.Sprintf("🔎 Last token analyzed %s ago", span(StreamMsg{ID: last[0].ID}.Age(b.now()))))
	} else {
		lines = append(lines, "🔎 No token analyzed yet")
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) position(ctx context.Context, mint string) (*Position, error) {
	h, err := b.rdb.HGetAll(ctx, "pos:"+mint).Result()
	if err != nil || h["amount"] == "" {
		return nil, err
	}
	num := func(k string) float64 { v, _ := strconv.ParseFloat(h[k], 64); return v }
	whole := func(k string) int64 { v, _ := strconv.ParseInt(h[k], 10, 64); return v }
	return &Position{
		Mint: mint, Amount: h["amount"], EntryUsd: num("entryUsd"), EntryTs: whole("entryTs"),
		LastUsd: num("lastUsd"), LastTs: whole("lastTs"), DryRun: h["dryRun"] == "true",
	}, nil
}

func (b *Bot) positions(ctx context.Context, m *Message) {
	mints, err := b.rdb.SMembers(ctx, "positions").Result()
	if err != nil {
		b.reply(ctx, m, "❌ "+esc(err.Error()), nil)
		return
	}
	sort.Strings(mints)
	shown := 0
	for _, mint := range mints {
		if p, err := b.position(ctx, mint); err == nil && p != nil {
			b.reply(ctx, m, positionText(*p, b.token(ctx, mint), b.now()), sellButtons(mint))
			shown++
		}
	}
	if shown == 0 {
		b.reply(ctx, m, "No open positions.", nil)
	}
}

func (b *Bot) pnl(ctx context.Context, m *Message) {
	shown := false
	for _, ledger := range []struct {
		key string
		dry bool
	}{{"guard:trades", false}, {"guard:trades:dry", true}} {
		raw, err := b.rdb.HVals(ctx, ledger.key).Result()
		if err != nil {
			b.reply(ctx, m, "❌ "+esc(err.Error()), nil)
			return
		}
		var trades []Trade
		for _, v := range raw {
			if t, ok := decode[Trade](v); ok {
				trades = append(trades, t)
			}
		}
		if len(trades) > 0 {
			b.reply(ctx, m, pnlText(trades, ledger.dry, b.now()), nil)
			shown = true
		}
	}
	if !shown {
		b.reply(ctx, m, "No trades in the last 24h.", nil)
	}
}
