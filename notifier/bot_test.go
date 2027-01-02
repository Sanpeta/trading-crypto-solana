package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const (
	token    = "123:SECRET-TOKEN"
	owner    = int64(1001)
	stranger = int64(666)
	mint     = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
)

// fakeTelegram records what the bot calls, and serves queued updates.
type fakeTelegram struct {
	mu      sync.Mutex
	calls   []call
	updates [][]Update
	waits   []int
	fail    []string // answers for the next sendMessage calls
}

type call struct {
	method string
	params map[string]any
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/bot"+token+"/")
	if !ok {
		http.Error(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var params map[string]any
	_ = json.NewDecoder(r.Body).Decode(&params)
	f.mu.Lock()
	defer f.mu.Unlock()
	if method == "getUpdates" {
		f.waits = append(f.waits, int(params["timeout"].(float64)))
		batch := []Update{}
		if len(f.updates) > 0 {
			batch, f.updates = f.updates[0], f.updates[1:]
		}
		result, _ := json.Marshal(batch)
		fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
		return
	}
	f.calls = append(f.calls, call{method, params})
	if method == "sendMessage" && len(f.fail) > 0 {
		fmt.Fprint(w, f.fail[0])
		f.fail = f.fail[1:]
		return
	}
	fmt.Fprint(w, `{"ok":true,"result":true}`)
}

// take returns the calls since the last time, as "method: text | buttons".
func (f *fakeTelegram) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		line := c.method + ":"
		if text, ok := c.params["text"].(string); ok {
			line += " " + text
		}
		if markup, ok := c.params["reply_markup"].(map[string]any); ok {
			line += " |"
			for _, row := range markup["inline_keyboard"].([]any) {
				for _, b := range row.([]any) {
					data := b.(map[string]any)["callback_data"].(string)
					if len(data) > 64 {
						panic("Telegram refuses buttons with more than 64 bytes of data: " + data)
					}
					line += " " + data
				}
			}
		}
		out = append(out, line)
	}
	f.calls = nil
	return out
}

type testBot struct {
	*Bot
	t     *testing.T
	tg    *fakeTelegram
	clock time.Time
}

func newTestBot(t *testing.T) *testBot {
	fake := &fakeTelegram{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	b := &testBot{t: t, tg: fake, clock: time.Unix(1_800_000_000, 0)}
	b.Bot = &Bot{
		tg: &Telegram{base: srv.URL, token: token, http: srv.Client()}, rdb: rdb, streams: NewStreams(rdb), signalCh: "trade_signal",
		chat: owner, allowed: map[int64]bool{owner: true}, now: func() time.Time { return b.clock },
		quiet: map[string]time.Time{}, manual: map[string]time.Time{},
	}
	return b
}

func (b *testBot) mode(m string) { b.rdb.Set(context.Background(), modeKey, m, 0) }

func (b *testBot) hold(dry bool) {
	ctx := context.Background()
	b.rdb.SAdd(ctx, "positions", mint)
	b.rdb.HSet(ctx, "pos:"+mint, "amount", "1001", "entryUsd", "5", "entryTs", b.clock.Unix()-600, "lastUsd", "6", "lastTs", b.clock.Unix(), "dryRun", fmt.Sprint(dry))
}

func (b *testBot) say(from int64, text string) []string {
	b.handle(context.Background(), Update{Message: &Message{From: &User{from}, Chat: Chat{from, "private"}, Text: text, Date: b.clock.Unix()}}, false)
	return b.tg.take()
}

func (b *testBot) tap(from int64, data string, age time.Duration) []string {
	b.handle(context.Background(), Update{Callback: &Callback{ID: "c", From: User{from}, Data: data, Message: &Message{ID: 7, Date: b.clock.Add(-age).Unix(), Chat: Chat{ID: owner}}}}, false)
	return b.tg.take()
}

// signals returns the orders sent since the last time.
func (b *testBot) signals() []string {
	ctx := context.Background()
	msgs, err := b.rdb.XRange(ctx, "trade_signal", "-", "+").Result()
	if err != nil {
		b.t.Fatal(err)
	}
	b.rdb.Del(ctx, "trade_signal")
	var out []string
	for _, m := range msgs {
		out = append(out, m.Values["data"].(string))
		fitsSchema(b.t, "trade_signal", m.Values["data"].(string))
	}
	return out
}

func (b *testBot) msg(payload string) StreamMsg {
	return StreamMsg{ID: fmt.Sprintf("%d-0", b.clock.UnixMilli()), Payload: payload}
}

func has(lines []string, parts ...string) bool {
	all := strings.Join(lines, "\n")
	for _, p := range parts {
		if !strings.Contains(all, p) {
			return false
		}
	}
	return true
}

// Nothing that a stranger sends may have any effect, or even an answer.
func TestStrangersCanDoNothing(t *testing.T) {
	b := newTestBot(t)
	b.mode("live")
	b.hold(false)
	for _, text := range []string{"/start", "/status", "/positions", "/pnl", "/pause", "/resume", "/whatever"} {
		if got := b.say(stranger, text); got != nil {
			t.Errorf("%s answered: %v", text, got)
		}
	}
	for _, data := range []string{"b:" + mint, "B:" + mint, "a:" + mint, "A:" + mint, "H:" + mint, "xb:" + mint} {
		if got := b.tap(stranger, data, 0); len(got) != 1 || !has(got, "not allowed") {
			t.Errorf("%s: %v", data, got)
		}
	}
	if got := b.signals(); got != nil {
		t.Fatalf("a stranger traded: %v", got)
	}
	if b.rdb.Exists(context.Background(), pausedKey).Val() != 0 {
		t.Error("a stranger paused the bot")
	}
	// A stranger in the same group as the owner is still a stranger.
	b.handle(context.Background(), Update{Message: &Message{From: &User{stranger}, Chat: Chat{owner, "supergroup"}, Text: "/pause"}}, false)
	if got := b.tg.take(); got != nil {
		t.Errorf("got %v", got)
	}
}

func TestRealMoneyNeedsASecondTap(t *testing.T) {
	b := newTestBot(t)
	b.mode("live")
	b.hold(false)
	for _, c := range []struct{ tap, confirm, signal string }{
		{"b", "B", `"action":"BUY","mint":"` + mint + `"`},
		{"h", "H", `"amount":"500"`},
		{"a", "A", `"amount":"1001"`},
	} {
		if got := b.tap(owner, c.tap+":"+mint, 0); !has(got, c.confirm+":"+mint, "x"+c.tap+":"+mint, "real money") || b.signals() != nil {
			t.Errorf("%s: %v", c.tap, got)
		}
		if got := b.tap(owner, c.confirm+":"+mint, 0); !has(got, "Order sent", "editMessageReplyMarkup: |") {
			t.Errorf("%s: %v", c.confirm, got)
		}
		if got := b.signals(); len(got) != 1 || !has(got, c.signal, `"reason":"manual"`) {
			t.Errorf("%s sent %v", c.confirm, got)
		}
	}
	if got := b.tap(owner, "xa:"+mint, 0); !has(got, "Cancelled", "h:"+mint, "a:"+mint) || b.signals() != nil {
		t.Errorf("cancel: %v", got)
	}
}

func TestPaperTradesAtOnce(t *testing.T) {
	b := newTestBot(t)
	b.mode("dry")
	b.hold(true)
	b.tap(owner, "h:"+mint, 24*time.Hour) // selling has no deadline
	got := b.signals()
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	var s map[string]any
	_ = json.Unmarshal([]byte(got[0]), &s)
	// the id position-manager gives to a decision about the same tokens
	if s["action"] != "SELL" || s["amount"] != "500" || s["dryRun"] != true || s["id"] != fmt.Sprintf("%s:%d:1001", mint, b.clock.Unix()-600) {
		t.Errorf("got %v", s)
	}
	// a paper position stays one when the executor goes live
	b.mode("live")
	b.tap(owner, "a:"+mint, 0)
	if got := b.signals(); len(got) != 1 || !has(got, `"dryRun":true`) {
		t.Errorf("got %v", got)
	}
}

func TestTapsThatMustNotTrade(t *testing.T) {
	b := newTestBot(t)
	check := func(name, data string, age time.Duration, answer string) {
		t.Helper()
		if got := b.tap(owner, data, age); !has(got, answer) || b.signals() != nil {
			t.Errorf("%s: %v", name, got)
		}
	}
	check("no executor", "b:"+mint, 0, "not running")
	b.mode("dry")
	check("old alert", "b:"+mint, 6*time.Minute, "more than 5m old")
	check("old alert, confirming", "B:"+mint, 6*time.Minute, "more than 5m old")
	check("sold already", "a:"+mint, 0, "no longer open")
	b.hold(false)
	check("real position, paper executor", "A:"+mint, 0, "can't be sold now")
	check("made up", "zz:"+mint, 0, "answerCallbackQuery")
	check("empty", "", 0, "answerCallbackQuery")
}

func TestCommands(t *testing.T) {
	b, ctx := newTestBot(t), context.Background()
	if got := b.say(owner, "/status"); !has(got, "executor is not running", "Open positions: 0", "No token analyzed yet") {
		t.Errorf("status: %v", got)
	}
	b.mode("live")
	b.hold(false)
	b.rdb.XAdd(ctx, &redis.XAddArgs{Stream: "trade_decisions", ID: fmt.Sprintf("%d-0", b.clock.Add(-3*time.Minute).UnixMilli()), Values: map[string]any{"data": "{}"}})
	if got := b.say(owner, "/pause@my_bot now"); !has(got, "paused") || b.rdb.Exists(ctx, pausedKey).Val() != 1 {
		t.Errorf("pause: %v", got)
	}
	b.rdb.Set(ctx, "executor:profile", "moderate", 0)
	if got := b.say(owner, "/status"); !has(got, "LIVE", "Profile: moderate", "Buying is paused", "Open positions: 1", "analyzed 3m ago") {
		t.Errorf("status: %v", got)
	}
	if got := b.say(owner, "/resume"); !has(got, "Buying again") || b.rdb.Exists(ctx, pausedKey).Val() != 0 {
		t.Errorf("resume: %v", got)
	}
	if got := b.say(owner, "/positions"); !has(got, "+20.0%", "cost $5.00, now $6.00", "open for 10m", mint, "h:"+mint) || has(got, "PAPER") {
		t.Errorf("positions: %v", got)
	}
	if got := b.say(owner, "/pnl"); !has(got, "No trades") {
		t.Errorf("pnl: %v", got)
	}
	now := b.clock.Unix()
	for i, v := range []string{
		fmt.Sprintf(`{"mint":"A","cost":100000000,"proceeds":150000000,"closedAt":%d}`, now-60),
		fmt.Sprintf(`{"mint":"B","cost":100000000,"proceeds":70000000,"closedAt":%d}`, now-60),
		fmt.Sprintf(`{"mint":"C","cost":100000000,"proceeds":900000000,"closedAt":%d}`, now-90000), // yesterday
		`{"mint":"D","cost":100000000}`, // open
	} {
		b.rdb.HSet(ctx, "guard:trades:dry", fmt.Sprint(i), v)
	}
	if got := b.say(owner, "/pnl"); len(got) != 1 || !has(got, "2 closed, 1 won", "+0.0200 SOL", "+10.0%", "PAPER") {
		t.Errorf("pnl: %v", got)
	}
	if got := b.say(owner, "/fly"); !has(got, "/positions") {
		t.Errorf("unknown: %v", got)
	}
	if got := b.say(owner, "hello"); got != nil {
		t.Errorf("small talk answered: %v", got)
	}
}

// What was sent while the bot was away must not run when it comes back, except
// stopping.
func TestLateUpdates(t *testing.T) {
	b := newTestBot(t)
	b.mode("dry")
	b.hold(true)
	from := &User{owner}
	chat := Chat{owner, "private"}
	tap := &Callback{ID: "c", From: User{owner}, Data: "a:" + mint, Message: &Message{ID: 1, Chat: chat, Date: b.clock.Unix()}}
	b.tg.updates = [][]Update{
		{{ID: 1, Callback: tap}, {ID: 2, Message: &Message{From: from, Chat: chat, Text: "/pause"}}, {ID: 3, Message: &Message{From: from, Chat: chat, Text: "/resume"}}},
		{},
		{{ID: 4, Callback: tap}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Listen(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for b.rdb.XLen(ctx, "trade_signal").Val() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := b.signals(); len(got) != 1 {
		t.Errorf("only the tap after coming back must trade: %v", got)
	}
	if got := b.tg.take(); !has(got, "too late", "paused") || has(got, "Buying again") {
		t.Errorf("got %v", got)
	}
	if b.tg.waits[0] != 0 || b.tg.waits[1] != 0 || b.tg.waits[2] != 30 {
		t.Errorf("must empty the queue before waiting for more: %v", b.tg.waits[:3])
	}
}

func TestSettingUp(t *testing.T) {
	b := newTestBot(t)
	b.chat, b.allowed = 0, map[int64]bool{}
	if got := b.say(777, "/start"); !has(got, "<code>777</code>", "TELEGRAM_CHAT_ID") {
		t.Errorf("got %v", got)
	}
	if got := b.say(777, "/pause"); has(got, "paused") {
		t.Errorf("nobody is allowed yet: %v", got)
	}

	for _, c := range []struct {
		chat, users string
		want        string
	}{
		{"1001", "", "1001 [1001]"},
		{"-100500", "", "-100500 []"}, // a group: nobody, until it is said who
		{"-100500", "1, 2", "-100500 [1 2]"},
		{"1001", "2", "1001 [2]"},
		{"", "", "0 []"},
	} {
		chat, allowed, err := loadPeople(c.chat, c.users)
		ids := []int64{}
		for _, id := range []int64{1, 2, 1001} {
			if allowed[id] {
				ids = append(ids, id)
			}
		}
		if got := fmt.Sprint(chat, ids); err != nil || got != c.want || len(ids) != len(allowed) {
			t.Errorf("%+v: got %s %v", c, got, err)
		}
	}
	for _, c := range [][2]string{{"@me", ""}, {"0", ""}, {"1", "bob"}, {"1", "-5"}} {
		if _, _, err := loadPeople(c[0], c[1]); err == nil {
			t.Errorf("%v accepted", c)
		}
	}
}

func TestAlerts(t *testing.T) {
	b, ctx := newTestBot(t), context.Background()
	approved := func(extra string) string {
		return `{"mint":"` + mint + `","pass":true,"score":61,` + extra + `"flags":[{"severity":"warn","message":"LP <5%"},{"severity":"info","message":"quiet"}],
			"metrics":{"name":"<b>Cat</b>","symbol":"CAT&","liquidity_sol":44.72,"top10_pct":0.285,"creator_pct":null,"round_trip_loss":0.027}}`
	}
	b.OnDecision(ctx, b.msg(approved("")))
	b.OnDecision(ctx, b.msg(approved(`"auto_buy":true,`)))
	b.OnDecision(ctx, b.msg(strings.Replace(approved(`"auto_buy":false,`), "true", "false", 1))) // rejected
	b.OnDecision(ctx, b.msg("not json"))
	if got := b.tg.take(); got != nil {
		t.Fatalf("nothing to decide, but got %v", got)
	}
	b.OnDecision(ctx, b.msg(approved(`"auto_buy":false,`)))
	got := b.tg.take()
	if !has(got, "&lt;b&gt;Cat&lt;/b&gt;", "CAT&amp;", "liquidity 44.7 SOL", "top 10 hold 28.5%", "costs 2.7%", "LP &lt;5%", "| b:"+mint) || has(got, "quiet") || has(got, "creator") {
		t.Fatalf("got %v", got)
	}

	// The name is remembered, and the result is worked out from the purchase.
	b.OnFill(ctx, b.msg(`{"action":"BUY","mint":"`+mint+`","outAmount":"1000","inUsdValue":10,"dryRun":true}`))
	if got := b.tg.take(); !has(got, "Bought", "Cat", "$10.00", "PAPER", "h:"+mint) {
		t.Errorf("buy: %v", got)
	}
	b.OnFill(ctx, b.msg(`{"action":"SELL","mint":"`+mint+`","inAmount":"500","outUsdValue":6.5,"dryRun":true,"reason":"take_profit"}`))
	if got := b.tg.take(); !has(got, "💰 Sold 50% of", "$6.50", "take profit", "+30.0%", "+$1.50") {
		t.Errorf("partial: %v", got)
	}
	b.OnFill(ctx, b.msg(`{"action":"SELL","mint":"`+mint+`","inAmount":"1000","outUsdValue":4,"reason":"stop_loss","unconfirmed":true}`))
	if got := b.tg.take(); !has(got, "🔴 Sold", "stop loss", "-60.0%", "-$6.00", "not confirmed") || has(got, "PAPER") || has(got, "% of") {
		t.Errorf("sale: %v", got)
	}
	b.OnFill(ctx, b.msg(`{"action":"SELL","mint":"unknownMint1234","inAmount":"5","outUsdValue":4}`))
	if got := b.tg.take(); !has(got, "⚪ Sold <b>unknow…1234</b> for $4.00") || has(got, "%") {
		t.Errorf("never bought here: %v", got)
	}

	// Away for a while: old news is not sent, but the cost is still learned.
	late := b.msg(`{"action":"BUY","mint":"L","outAmount":"100","inUsdValue":1}`)
	b.clock = b.clock.Add(11 * time.Minute)
	b.OnFill(ctx, late)
	if got := b.tg.take(); got != nil {
		t.Errorf("old news: %v", got)
	}
	b.OnFill(ctx, b.msg(`{"action":"SELL","mint":"L","inAmount":"100","outUsdValue":2}`))
	if got := b.tg.take(); !has(got, "+100.0%") {
		t.Errorf("got %v", got)
	}
}

func TestErrorsWorthTelling(t *testing.T) {
	b, ctx := newTestBot(t), context.Background()
	b.mode("dry")
	send := func(payload string) bool {
		b.OnError(ctx, b.msg(payload))
		return len(b.tg.take()) == 1
	}
	e := func(action, m, stage, status string) string {
		return fmt.Sprintf(`{"action":%q,"mint":%q,"stage":%q,"status":%q,"error":"boom"}`, action, m, stage, status)
	}
	for _, c := range []struct {
		name, payload string
		want          bool
	}{
		{"automatic BUY without a quote", e("BUY", "A", "order", ""), false},
		{"already holding", e("BUY", "A", "guard", "already_holding"), false},
		{"daily loss reached", e("BUY", "A", "guard", "daily_loss"), true},
		{"daily loss, next token", e("BUY", "B", "guard", "daily_loss"), false},
		{"sale failed", e("SELL", "A", "confirm", "failed"), true},
		{"sale failed again", e("SELL", "A", "confirm", "failed"), false},
		{"another sale failed", e("SELL", "B", "confirm", "failed"), true},
		{"BUY that may have happened", e("BUY", "C", "execute", "unknown"), true},
	} {
		if got := send(c.payload); got != c.want {
			t.Errorf("%s: told = %v", c.name, got)
		}
	}
	b.clock = b.clock.Add(quietFor)
	if !send(e("SELL", "A", "confirm", "failed")) {
		t.Error("still failing after a while must be said again")
	}
	// An order from here always gets an answer.
	b.tap(owner, "b:"+mint, 0)
	for range 2 {
		if !send(e("BUY", mint, "guard", "already_holding")) {
			t.Error("the person who tapped must know")
		}
	}
}

func TestSendRetries(t *testing.T) {
	b, ctx := newTestBot(t), context.Background()
	b.tg.fail = []string{`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`}
	if err := b.Bot.tg.Send(ctx, owner, "hi", nil); err != nil || len(b.tg.take()) != 2 {
		t.Errorf("must be sent after the pause: %v", err)
	}
	b.tg.fail = []string{`{"ok":false,"error_code":400,"description":"chat not found"}`}
	if err := b.Bot.tg.Send(ctx, owner, "hi", nil); err == nil || len(b.tg.take()) != 1 {
		t.Errorf("a refusal must not be repeated: %v", err)
	}
}

// The token is in the URL of every request, and Go prints URLs in its errors.
func TestTheTokenIsNeverPrinted(t *testing.T) {
	tg := &Telegram{base: "http://127.0.0.1:1", token: token, http: &http.Client{}}
	_, err := tg.Updates(context.Background(), 0, 0)
	if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "<token>") {
		t.Errorf("got %v", err)
	}
	tg.base = "http://bad host"
	if _, err := tg.Updates(context.Background(), 0, 0); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("got %v", err)
	}
}

func TestPart(t *testing.T) {
	for _, c := range []struct {
		amount  string
		percent int64
		want    string
	}{{"1001", 50, "500"}, {"1001", 100, "1001"}, {"1", 50, "0"}, {"", 50, "0"}, {"x", 50, "0"}, {"340282366920938463463374607431768211456", 50, "170141183460469231731687303715884105728"}} {
		if got := part(c.amount, c.percent); got != c.want {
			t.Errorf("%s * %d%%: %s", c.amount, c.percent, got)
		}
	}
}
