// Command recorder keeps a permanent record in Postgres of everything that
// goes through the event bus, and follows the price of every analyzed token.
//
//	recorder                    record (what the container runs)
//	recorder report [-days 7]   print how the trades went, and whether the risk
//	                            filter is choosing well
//
// It only reads from Redis and has no trading controls.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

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
	opt.DB = getEnvInt("REDIS_DB", 0)
	return redis.NewClient(opt)
}

// openStore waits for Postgres, which may still be starting, and migrates it.
func openStore(ctx context.Context) (*Store, error) {
	// Without DATABASE_URL, the standard PGHOST, PGUSER, PGPASSWORD... are used.
	pool, err := pgxpool.New(ctx, getEnv("DATABASE_URL", ""))
	if err != nil {
		return nil, err
	}
	s := &Store{db: pool}
	for {
		if err = pool.Ping(ctx); err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil, err
		}
		log.Printf("⏳ waiting for Postgres: %v", err)
		sleep(ctx, 2*time.Second)
	}
	return s, s.Migrate(ctx)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) > 1 && os.Args[1] == "report" {
		flags := flag.NewFlagSet("report", flag.ExitOnError)
		days := flags.Int("days", 7, "how many days to look back")
		costs := flags.Float64("costs", defaultCosts, "network costs per position, in SOL")
		asJSON := flags.Bool("json", false, "print only the trading results, as JSON")
		_ = flags.Parse(os.Args[2:])
		s, err := openStore(ctx)
		if err == nil && *asJSON {
			err = s.WriteJSON(ctx, os.Stdout, *days, *costs)
		} else if err == nil {
			if err = s.TradingReport(ctx, os.Stdout, *days, *costs); err == nil {
				fmt.Println()
				err = s.Report(ctx, os.Stdout, *days)
			}
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}

	s, err := openStore(ctx)
	if err != nil {
		log.Fatalf("postgres: %v", err)
	}
	log.Println("🗄️ database ready")
	rdb := connectRedis()

	var wg sync.WaitGroup
	for stream, save := range map[string]func(context.Context, string, string) error{
		getEnv("TRADE_SIGNAL_RAW_CHANNEL", "trade_signal_raw"): s.SaveSignal,
		getEnv("TRADE_DECISIONS_CHANNEL", "trade_decisions"):   s.SaveDecision,
		getEnv("TRADE_FILLS_CHANNEL", "trade_fills"):           s.SaveFill,
		getEnv("TRADE_ERRORS_CHANNEL", "trade_errors"):         s.SaveError,
	} {
		wg.Go(func() { consume(ctx, rdb, stream, save) })
	}
	wg.Go(func() {
		follow(ctx, s, &jupiterPrices{
			base:   strings.TrimRight(getEnv("JUP_BASE", "https://api.jup.ag"), "/"),
			apiKey: getEnv("JUP_API_KEY", ""),
			http:   &http.Client{Timeout: 10 * time.Second},
		})
	})
	wg.Go(func() {
		every := time.Duration(max(getEnvInt("MARKS_INTERVAL_SECONDS", 10), 1)) * time.Second
		for ctx.Err() == nil {
			if err := saveMarks(ctx, rdb, s); err != nil && ctx.Err() == nil {
				log.Printf("⚠️ positions: %v", err)
			}
			sleep(ctx, every)
		}
	})
	log.Println("📼 recording")
	wg.Wait()
}
