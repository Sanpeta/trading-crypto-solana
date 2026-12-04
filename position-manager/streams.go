// Code shared by every Go service. Keep the copies identical:
//   solana-executor/streams.go, position-manager/streams.go, dashboard/streams.go
// (CI fails if they differ).

package main

import (
	"context"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Streams is the event bus: Redis Streams with consumer groups (at-least-once,
// nothing lost across restarts) plus an optional Pub/Sub mirror so that
// `redis-cli SUBSCRIBE` and older tools keep working.
type Streams struct {
	rdb    *redis.Client
	maxLen int64
	mirror bool
}

// StreamMsg is one delivered message.
type StreamMsg struct {
	ID      string
	Payload string
}

// AddedAt is when the message was added (the stream ID's millisecond part).
func (m StreamMsg) AddedAt() time.Time {
	ms, err := strconv.ParseInt(strings.SplitN(m.ID, "-", 2)[0], 10, 64)
	if err != nil {
		return time.Now()
	}
	return time.UnixMilli(ms)
}

// Age is how long ago the message was added.
func (m StreamMsg) Age(now time.Time) time.Duration {
	return now.Sub(m.AddedAt())
}

func NewStreams(rdb *redis.Client) *Streams {
	maxLen, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("STREAM_MAXLEN")), 10, 64)
	if err != nil || maxLen <= 0 {
		maxLen = 10000
	}
	mirror := true
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("PUBSUB_MIRROR"))); v == "false" || v == "0" || v == "no" {
		mirror = false
	}
	return &Streams{rdb: rdb, maxLen: maxLen, mirror: mirror}
}

// Publish appends payload to the stream (trimmed to ~STREAM_MAXLEN) and mirrors
// it to the Pub/Sub channel of the same name.
func (s *Streams) Publish(ctx context.Context, stream, payload string) error {
	err := s.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: stream,
		MaxLen: s.maxLen,
		Approx: true,
		Values: map[string]any{"data": payload},
	}).Err()
	if err != nil {
		return err
	}
	if s.mirror {
		_ = s.rdb.Publish(ctx, stream, payload).Err()
	}
	return nil
}

// Consume reads stream as part of consumer group `group`, calling handle for
// every message and acknowledging it afterwards. On start it first re-delivers
// this consumer's pending (unacknowledged) messages, so a crash loses nothing.
// A new group starts at the end of the stream: old history is never replayed.
func (s *Streams) Consume(ctx context.Context, stream, group string, handle func(StreamMsg)) error {
	if err := s.rdb.XGroupCreateMkStream(ctx, stream, group, "$").Err(); err != nil &&
		!strings.Contains(err.Error(), "BUSYGROUP") {
		return err
	}
	consumer := consumerName()
	log.Printf("📥 stream=%s group=%s consumer=%s", stream, group, consumer)

	// Own pending messages first (cursor moves past each one), then ">" (new).
	cursor := "0"
	for ctx.Err() == nil {
		res, err := s.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    group,
			Consumer: consumer,
			Streams:  []string{stream, cursor},
			Count:    50,
			Block:    5 * time.Second,
		}).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("⚠️ XREADGROUP %s: %v (retrying)", stream, err)
			time.Sleep(time.Second)
			continue
		}
		var lastID string
		for _, st := range res {
			for _, m := range st.Messages {
				lastID = m.ID
				payload, _ := m.Values["data"].(string)
				handle(StreamMsg{ID: m.ID, Payload: payload})
				if err := s.rdb.XAck(ctx, stream, group, m.ID).Err(); err != nil {
					log.Printf("⚠️ XACK %s %s: %v", stream, m.ID, err)
				}
			}
		}
		cursor = nextCursor(cursor, lastID)
	}
	return ctx.Err()
}

// consumerName is stable across restarts (a container hostname is not), so a
// restarted service picks up its own pending messages. Set CONSUMER_NAME only
// when running several replicas of the same service.
func consumerName() string {
	if v := strings.TrimSpace(os.Getenv("CONSUMER_NAME")); v != "" {
		return v
	}
	return "main"
}

// nextCursor moves past the last pending id read; an empty read while
// replaying means the pending list is drained, so switch to new messages.
func nextCursor(cursor, lastID string) string {
	if cursor == ">" || lastID == "" {
		return ">"
	}
	return lastID
}
