package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const group = "recorder"

// consume stores every message of a stream, in order. A message is only
// acknowledged once it is stored: while Postgres is down it is retried, and
// after a crash Redis delivers it again.
//
// Unlike the other services (see streams.go), the group starts at the
// beginning of the stream, so whatever happened before the recorder was
// installed is recorded too, as far back as Redis keeps it.
func consume(ctx context.Context, rdb *redis.Client, stream string, save func(ctx context.Context, id, payload string) error) {
	cursor := "0" // own unacknowledged messages first, then ">" (new ones)
	ready := false
	for ctx.Err() == nil {
		if !ready {
			err := rdb.XGroupCreateMkStream(ctx, stream, group, "0").Err()
			if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
				log.Printf("⚠️ %s: %v (retrying)", stream, err)
				sleep(ctx, 2*time.Second)
				continue
			}
			ready, cursor = true, "0"
		}
		res, err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: group, Consumer: "main", Streams: []string{stream, cursor}, Count: 100, Block: 5 * time.Second,
		}).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			ready = !strings.Contains(err.Error(), "NOGROUP") // Redis was wiped
			log.Printf("⚠️ %s: %v (retrying)", stream, err)
			sleep(ctx, time.Second)
			continue
		}

		last := ""
		for _, st := range res {
			for _, m := range st.Messages {
				payload, _ := m.Values["data"].(string)
				if !store(ctx, stream, m.ID, payload, save) {
					return // shutting down: the message stays pending
				}
				if err := rdb.XAck(ctx, stream, group, m.ID).Err(); err != nil {
					log.Printf("⚠️ %s %s: ack: %v", stream, m.ID, err)
				}
				last = m.ID
			}
		}
		if cursor != ">" {
			cursor = last
			if last == "" {
				cursor = ">"
			}
		}
	}
}

// store retries until the message is saved. Returns false only on shutdown.
func store(ctx context.Context, stream, id, payload string, save func(ctx context.Context, id, payload string) error) bool {
	for wait := time.Second; ; wait = min(wait*2, 30*time.Second) {
		err := save(ctx, id, payload)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if permanent(err) {
			log.Printf("⏭️ %s %s skipped, it can't be stored: %v", stream, id, err)
			return true
		}
		log.Printf("⚠️ %s %s not stored: %v (retrying in %v)", stream, id, err, wait)
		sleep(ctx, wait)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
