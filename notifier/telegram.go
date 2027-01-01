package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Telegram is a minimal client of the Bot API.
type Telegram struct {
	base  string // https://api.telegram.org
	token string
	http  *http.Client
}

type User struct {
	ID int64 `json:"id"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"` // private | group | supergroup | channel
}

type Message struct {
	ID   int64  `json:"message_id"`
	Date int64  `json:"date"`
	From *User  `json:"from"`
	Chat Chat   `json:"chat"`
	Text string `json:"text"`
}

// Callback is a tap on a button.
type Callback struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"` // the one with the button
	Data    string   `json:"data"`
}

type Update struct {
	ID       int64     `json:"update_id"`
	Message  *Message  `json:"message"`
	Callback *Callback `json:"callback_query"`
}

// Button runs an action (data, at most 64 bytes).
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

// Keyboard is the rows of buttons under a message.
type Keyboard [][]Button

func (k Keyboard) markup() any {
	if k == nil {
		k = Keyboard{} // an empty one removes the buttons
	}
	return map[string]any{"inline_keyboard": k}
}

// apiError is an answer from Telegram that isn't a success.
type apiError struct {
	Code       int
	Text       string
	RetryAfter time.Duration
}

func (e *apiError) Error() string { return fmt.Sprintf("telegram %d: %s", e.Code, e.Text) }

func (t *Telegram) call(ctx context.Context, method string, params, result any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/bot"+t.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return t.scrub(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		return t.scrub(err)
	}
	defer resp.Body.Close()
	var answer struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Code        int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&answer); err != nil {
		return fmt.Errorf("telegram %s: HTTP %d: %w", method, resp.StatusCode, err)
	}
	if !answer.OK {
		return &apiError{answer.Code, answer.Description, time.Duration(answer.Parameters.RetryAfter) * time.Second}
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(answer.Result, result)
}

// scrub removes the token, which is part of the URL that HTTP errors repeat.
// Whoever has it controls the bot.
func (t *Telegram) scrub(err error) error {
	if t.token == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), t.token, "<token>"))
}

// Updates waits up to `wait` for what people sent after `offset`.
func (t *Telegram) Updates(ctx context.Context, offset int64, wait time.Duration) ([]Update, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+15*time.Second)
	defer cancel()
	var out []Update
	err := t.call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": int(wait.Seconds()), "allowed_updates": []string{"message", "callback_query"},
	}, &out)
	return out, err
}

// Send posts an HTML message, trying again when Telegram is busy or away.
func (t *Telegram) Send(ctx context.Context, chat int64, html string, buttons Keyboard) error {
	params := map[string]any{
		"chat_id": chat, "text": html, "parse_mode": "HTML", "link_preview_options": map[string]bool{"is_disabled": true},
	}
	if buttons != nil {
		params["reply_markup"] = buttons.markup()
	}
	var err error
	for wait := time.Second; wait <= 8*time.Second; wait *= 2 {
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = t.call(callCtx, "sendMessage", params, nil)
		cancel()
		var refused *apiError
		if err == nil || ctx.Err() != nil || (errors.As(err, &refused) && refused.Code != 429 && refused.Code < 500) {
			return err
		}
		pause := wait
		if refused != nil {
			pause = min(max(wait, refused.RetryAfter), time.Minute)
		}
		sleep(ctx, pause)
	}
	return err
}

// Answer ends the loading state of a button, with a short text.
func (t *Telegram) Answer(ctx context.Context, callbackID, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return t.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": callbackID, "text": text}, nil)
}

// SetButtons replaces the buttons of a message.
func (t *Telegram) SetButtons(ctx context.Context, m *Message, buttons Keyboard) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return t.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": m.Chat.ID, "message_id": m.ID, "reply_markup": buttons.markup()}, nil)
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
