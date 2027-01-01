// Package telegram sends messages through the Telegram Bot API.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// BaseURL is the Telegram Bot API endpoint.
const BaseURL = "https://api.telegram.org"

// MaxLen is Telegram's message length limit.
const MaxLen = 4096

// Client sends HTML-formatted messages to one chat.
type Client struct {
	HTTP    *http.Client
	BaseURL string
	Token   string
	ChatID  string
}

// Send posts one HTML message (at most MaxLen characters). If Telegram
// rejects it, Send retries once as plain text (see PlainText). It returns a
// rejection only if the plain text was rejected too; any other failure of
// the retry is returned as is, so the caller retries later.
func (c *Client) Send(ctx context.Context, html string) error {
	_, err := c.SendID(ctx, html, nil)
	return err
}

// SendID is Send that also returns the id of the message Telegram created.
// A non-nil kb is attached to the message, also when it is resent as plain
// text.
func (c *Client) SendID(ctx context.Context, html string, kb *InlineKeyboard) (int64, error) {
	id, err := c.send(ctx, html, "HTML", kb)
	if !IsRejected(err) {
		return id, err
	}
	id, perr := c.send(ctx, PlainText(html), "", kb)
	if perr != nil {
		if IsRejected(perr) {
			return 0, err
		}
		return 0, fmt.Errorf("plain-text resend after %v: %w", err, perr)
	}
	slog.Warn("telegram rejected HTML, sent as plain text", "err", err)
	return id, nil
}

type silentKey struct{}

// Silent returns a context whose messages arrive without a sound.
func Silent(ctx context.Context) context.Context {
	return context.WithValue(ctx, silentKey{}, true)
}

// maxRetryAfter is the longest rate-limit wait Send sits out; a longer one
// fails, and the caller retries on its next run.
const maxRetryAfter = 60 * time.Second

// send posts once and, if Telegram rate-limits it (429 with retry_after),
// waits as asked and posts once more.
func (c *Client) send(ctx context.Context, text, parseMode string, kb *InlineKeyboard) (int64, error) {
	id, err := c.post(ctx, text, parseMode, kb)
	var e *APIError
	if !errors.As(err, &e) || e.Code != http.StatusTooManyRequests || e.RetryAfter <= 0 {
		return id, err
	}
	wait := time.Duration(e.RetryAfter) * time.Second
	if wait > maxRetryAfter {
		return 0, err
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return 0, err
	case <-t.C:
	}
	return c.post(ctx, text, parseMode, kb)
}

func (c *Client) post(ctx context.Context, text, parseMode string, kb *InlineKeyboard) (int64, error) {
	msg := map[string]any{
		"chat_id":              c.ChatID,
		"text":                 text,
		"link_preview_options": map[string]bool{"is_disabled": true},
	}
	if parseMode != "" {
		msg["parse_mode"] = parseMode
	}
	if ctx.Value(silentKey{}) != nil {
		msg["disable_notification"] = true
	}
	if kb != nil {
		msg["reply_markup"] = kb
	}
	res, err := c.call(ctx, "sendMessage", msg, 1<<20)
	if err != nil {
		return 0, err
	}
	// The message went out: a result without an id only costs its votes.
	var sent struct {
		MessageID int64 `json:"message_id"`
	}
	json.Unmarshal(res, &sent)
	return sent.MessageID, nil
}

// call posts body to a Bot API method and returns the response's result,
// reading at most maxBytes of the response.
func (c *Client) call(ctx context.Context, method string, body any, maxBytes int64) (json.RawMessage, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/bot"+c.Token+"/"+method, bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("telegram: build request failed") // the URL holds the token
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// *url.Error prints the URL, which contains the bot token.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, &networkError{fmt.Errorf("telegram: %w", err)}
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err := json.Unmarshal(raw, &r); err != nil {
		err = fmt.Errorf("telegram: http %d: bad response", resp.StatusCode)
		if rerr != nil || temporaryStatus(resp.StatusCode) { // cut off, or a proxy's error page
			return nil, &networkError{err}
		}
		return nil, err
	}
	if !r.OK {
		return nil, &APIError{Code: resp.StatusCode, Description: r.Description, RetryAfter: r.Parameters.RetryAfter}
	}
	return r.Result, nil
}

// InlineKeyboard is a reply_markup of buttons under a message (Bot API
// InlineKeyboardMarkup). A click on a button sends its Data back as a
// callback query.
type InlineKeyboard struct {
	Rows [][]Button `json:"inline_keyboard"`
}

// Button is an inline keyboard button; Data must be 1-64 bytes.
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

// AnswerCallback answers a callback query, which ends the progress shown on
// the clicked button; text, if set, is shown to the user (0-200 characters).
func (c *Client) AnswerCallback(ctx context.Context, queryID, text string) error {
	_, err := c.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": queryID, "text": text}, 1<<16)
	return err
}

// EditKeyboard replaces the inline keyboard of a message in the chat. Setting
// the keyboard the message already has is not an error.
func (c *Client) EditKeyboard(ctx context.Context, messageID int64, kb *InlineKeyboard) error {
	_, err := c.call(ctx, "editMessageReplyMarkup", map[string]any{"chat_id": c.ChatID, "message_id": messageID, "reply_markup": kb}, 1<<20)
	if isAPIError(err, http.StatusBadRequest, "message is not modified") {
		return nil
	}
	return err
}

// React sets the bot's reaction on a message in the chat to emoji, which
// must be one of the Bot API's ReactionTypeEmoji emoji; it replaces the
// bot's earlier reaction there.
func (c *Client) React(ctx context.Context, messageID int64, emoji string) error {
	_, err := c.call(ctx, "setMessageReaction", map[string]any{"chat_id": c.ChatID, "message_id": messageID,
		"reaction": []Reaction{{Type: "emoji", Emoji: emoji}}}, 1<<16)
	return err
}

// IsQueryTooOld reports whether Telegram refused to answer a callback query
// because its time to answer is over.
func IsQueryTooOld(err error) bool {
	return isAPIError(err, http.StatusBadRequest, "query is too old")
}

// isAPIError reports whether err is a Bot API error with this HTTP code whose
// description contains desc (case-insensitive).
func isAPIError(err error, code int, desc string) bool {
	var e *APIError
	return errors.As(err, &e) && e.Code == code && strings.Contains(strings.ToLower(e.Description), desc)
}

// Update is the part of a Bot API update newsagent reads: a message, a
// change of the reactions a user set on a message, or a click on an inline
// keyboard button.
type Update struct {
	UpdateID        int64            `json:"update_id"`
	Message         *Message         `json:"message"`
	MessageReaction *MessageReaction `json:"message_reaction"`
	CallbackQuery   *CallbackQuery   `json:"callback_query"`
}

// CallbackQuery is a click on an inline keyboard button. Message is the
// message with the button (only its id and chat are read; date 0 means it is
// no longer accessible); it is missing if Telegram identifies the message by
// inline_message_id instead.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    *User    `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

// Message is an incoming message.
type Message struct {
	MessageID int64  `json:"message_id"`
	From      *User  `json:"from"`
	Chat      Chat   `json:"chat"`
	Date      int64  `json:"date"`
	Text      string `json:"text"`
	// ReplyTo is the message this one replies to; only its id is read.
	ReplyTo *struct {
		MessageID int64 `json:"message_id"`
	} `json:"reply_to_message"`
}

// MessageReaction is a change of the reactions a user set on a message.
type MessageReaction struct {
	Chat        Chat       `json:"chat"`
	MessageID   int64      `json:"message_id"`
	User        *User      `json:"user"`
	Date        int64      `json:"date"`
	OldReaction []Reaction `json:"old_reaction"`
	NewReaction []Reaction `json:"new_reaction"`
}

// Reaction is a reaction type; Emoji is set for type "emoji".
type Reaction struct {
	Type  string `json:"type"`
	Emoji string `json:"emoji"`
}

// User is a Telegram user or bot.
type User struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

// Chat is a Telegram chat.
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// UpdatesLimit is how many updates Updates asks for at once.
const UpdatesLimit = 20

// Updates fetches pending messages, reactions and button clicks with
// getUpdates, without waiting for new ones. offset > 0 confirms every update
// before it, so Telegram drops them; offset 0 returns the earliest unconfirmed updates.
// Only one program may read a bot's updates: never call this with a bot
// token another program reads updates for.
func (c *Client) Updates(ctx context.Context, offset int64) ([]Update, error) {
	req := map[string]any{
		"limit":           UpdatesLimit,
		"timeout":         0,
		"allowed_updates": []string{"message", "message_reaction", "callback_query"},
	}
	if offset > 0 {
		req["offset"] = offset
	}
	// A message can carry the message it replies to, both up to 4096
	// characters plus link entities: allow for UpdatesLimit large ones.
	res, err := c.call(ctx, "getUpdates", req, 8<<20)
	if err != nil {
		return nil, err
	}
	var ups []Update
	if err := json.Unmarshal(res, &ups); err != nil {
		return nil, errors.New("telegram: getUpdates: bad result")
	}
	return ups, nil
}

// APIError is an error response from the Bot API.
type APIError struct {
	Code        int
	Description string
	RetryAfter  int // seconds, set on 429
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram: http %d: %s", e.Code, e.Description)
}

// networkError is a request that got no usable answer from the Bot API.
type networkError struct{ error }

func (e *networkError) Unwrap() error { return e.error }

func temporaryStatus(code int) bool { return code == http.StatusTooManyRequests || code >= 500 }

// IsTemporary reports whether the same call may work later: no usable answer
// (timeout, network error), a rate limit or a server error.
func IsTemporary(err error) bool {
	var ne *networkError
	var ae *APIError
	return errors.As(err, &ne) || errors.As(err, &ae) && temporaryStatus(ae.Code)
}

// rejections are Bot API errors caused by the message itself.
var rejections = []string{"can't parse entities", "message is too long", "message text is empty", "text must be non-empty"}

// IsRejected reports whether Telegram refused the message because of its
// content, so sending the same message again can never succeed.
func IsRejected(err error) bool {
	for _, r := range rejections {
		if isAPIError(err, http.StatusBadRequest, r) {
			return true
		}
	}
	return false
}

// Split cuts text into chunks of at most limit bytes at line boundaries.
// Lines longer than limit are cut by cut, so each chunk stays valid HTML.
func Split(text string, limit int) []string {
	parts := SplitParts(text, limit)
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = p.Text
	}
	return out
}

// Part is one chunk of a split text: Text is text[Start:End].
type Part struct {
	Text       string
	Start, End int
}

// SplitParts is Split that also tells where each chunk is in text. Chunks
// are in order and never overlap; the newlines and spaces between them are
// dropped.
func SplitParts(text string, limit int) []Part {
	text = strings.TrimRight(text, "\n")
	var out []Part
	start, end := -1, 0 // the current chunk is text[start:end]; start < 0: none
	add := func(s, e int) { out = append(out, Part{text[s:e], s, e}) }
	flush := func() {
		if start >= 0 {
			add(start, end)
			start = -1
		}
	}
	for pos := 0; pos <= len(text); {
		ls, le := pos, len(text) // the line is text[ls:le]
		if n := strings.IndexByte(text[pos:], '\n'); n >= 0 {
			le = pos + n
		}
		pos = le + 1
		for le-ls > limit {
			flush()
			n := cut(text[ls:le], limit)
			add(ls, ls+n)
			for ls += n; ls < le && text[ls] == ' '; ls++ {
			}
		}
		if start >= 0 && end-start+1+le-ls > limit {
			flush()
		}
		if start < 0 && le > ls {
			start = ls
		}
		if start >= 0 {
			end = le
		}
	}
	if start >= 0 && strings.TrimSpace(text[start:end]) != "" {
		add(start, end)
	}
	return out
}

// cut returns where to cut s so that s[:n] is at most limit bytes. It prefers
// the last space, then the last other point that is outside any tag, element
// or entity and on a rune boundary. If there is none, it cuts at a rune
// boundary (Telegram may then reject the part).
func cut(s string, limit int) int {
	best, space := 0, 0
	depth, inTag, closing, inEnt := 0, false, false, false
	for i := 0; i < len(s) && i <= limit; i++ {
		if i > 0 && depth == 0 && !inTag && !inEnt && utf8.RuneStart(s[i]) {
			best = i
			if s[i] == ' ' {
				space = i
			}
		}
		switch c := s[i]; {
		case inTag:
			if c == '>' {
				inTag = false
				if closing {
					depth--
				} else {
					depth++
				}
			}
		case inEnt:
			inEnt = c != ';'
		case c == '<':
			inTag, closing = true, i+1 < len(s) && s[i+1] == '/'
		case c == '&':
			inEnt = true
		}
	}
	switch {
	case space > 0:
		return space
	case best > 0:
		return best
	}
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n == 0 {
		return limit
	}
	return n
}

var (
	anchorRe = regexp.MustCompile(`<a href="([^"]*)">(.*?)</a>`)
	tagRe    = regexp.MustCompile(`<[^>]*>`)
)

// PlainText turns a message from this program's HTML into plain text:
// links become "label url", other tags are dropped, entities unescaped, and
// the result is cut to MaxLen UTF-16 units (Telegram's length unit).
func PlainText(h string) string {
	s := html.UnescapeString(tagRe.ReplaceAllString(anchorRe.ReplaceAllString(h, "$2 $1"), ""))
	n := 0
	for i, r := range s {
		if n += utf16.RuneLen(r); n > MaxLen-1 {
			return s[:i] + "…"
		}
	}
	return s
}
