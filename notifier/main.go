// Command notifier is the Telegram bot: it announces approved tokens and
// trades, and takes commands and orders from the people allowed to give them.
//
// It never sees the wallet key. Orders go to the executor like any other
// signal, and the account limits there apply to them too.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

func getEnv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// connectRedis accepts a redis:// URL or a plain host:port.
func connectRedis() *redis.Client {
	addr := getEnv("REDIS_ADDR", "redis://localhost:6379")
	opt, err := redis.ParseURL(addr)
	if err != nil {
		opt = &redis.Options{Addr: addr}
	}
	if pass := getEnv("REDIS_PASSWORD", ""); pass != "" {
		opt.Password = pass
	}
	if db, err := strconv.Atoi(getEnv("REDIS_DB", "0")); err == nil {
		opt.DB = db
	}
	return redis.NewClient(opt)
}

// loadPeople reads where alerts go and who may give orders. In a private chat
// both are the same person. In a group it has to be said who: being able to
// read the alerts is no reason to be able to trade.
func loadPeople(chatID, users string) (chat int64, allowed map[int64]bool, err error) {
	allowed = map[int64]bool{}
	if chatID != "" {
		if chat, err = strconv.ParseInt(chatID, 10, 64); err != nil || chat == 0 {
			return 0, nil, fmt.Errorf("TELEGRAM_CHAT_ID: %q is not a chat id", chatID)
		}
	}
	for _, u := range strings.Split(users, ",") {
		if u = strings.TrimSpace(u); u == "" {
			continue
		}
		id, err := strconv.ParseInt(u, 10, 64)
		if err != nil || id <= 0 {
			return 0, nil, fmt.Errorf("TELEGRAM_ALLOWED_USERS: %q is not a user id", u)
		}
		allowed[id] = true
	}
	if len(allowed) == 0 && chat > 0 { // groups have negative ids
		allowed[chat] = true
	}
	return chat, allowed, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	token := getEnv("TELEGRAM_BOT_TOKEN", "")
	if token == "" {
		log.Println("💤 TELEGRAM_BOT_TOKEN is not set: Telegram is off")
		<-ctx.Done() // exiting would make docker restart it forever
		return
	}
	chat, allowed, err := loadPeople(getEnv("TELEGRAM_CHAT_ID", ""), getEnv("TELEGRAM_ALLOWED_USERS", ""))
	if err != nil {
		log.Fatalf("❌ %v", err)
	}

	rdb := connectRedis()
	if err := rdb.Ping(ctx).Err(); err != nil {
		log.Fatalf("❌ redis: %v", err)
	}
	bot := &Bot{
		tg: &Telegram{
			base:  strings.TrimRight(getEnv("TELEGRAM_API", "https://api.telegram.org"), "/"),
			token: token,
			http:  &http.Client{},
		},
		rdb: rdb, streams: NewStreams(rdb), signalCh: getEnv("TRADE_SIGNAL_CHANNEL", "trade_signal"),
		chat: chat, allowed: allowed, now: time.Now,
		quiet: map[string]time.Time{}, manual: map[string]time.Time{},
	}
	if chat == 0 {
		log.Println("👋 TELEGRAM_CHAT_ID is not set: send /start to the bot and it will tell you yours")
	} else {
		log.Printf("💬 alerts go to chat %d, %d people may give orders", chat, len(allowed))
		for stream, handle := range map[string]func(context.Context, StreamMsg){
			getEnv("TRADE_DECISIONS_CHANNEL", "trade_decisions"): bot.OnDecision,
			getEnv("TRADE_FILLS_CHANNEL", "trade_fills"):         bot.OnFill,
			getEnv("TRADE_ERRORS_CHANNEL", "trade_errors"):       bot.OnError,
		} {
			go func() {
				err := bot.streams.Consume(ctx, stream, "notifier", func(m StreamMsg) { handle(ctx, m) })
				if ctx.Err() == nil {
					log.Fatalf("❌ %s consumer stopped: %v", stream, err)
				}
			}()
		}
	}
	bot.Listen(ctx)
}
