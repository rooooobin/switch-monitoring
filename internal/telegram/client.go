package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultAPIBase is the official Bot API root.
const DefaultAPIBase = "https://api.telegram.org"

// Client wraps the Telegram Bot API.
type Client struct {
	token   string
	proxy   string
	client  *http.Client
	apiBase string
}

// NewClient creates a new Telegram client.
func NewClient(token, proxy string) (*Client, error) {
	c := &http.Client{Timeout: 35 * time.Second} // slightly higher than the 30s long-poll timeout
	if proxy != "" {
		proxyStr := strings.ReplaceAll(proxy, "localhost", "127.0.0.1")
		proxyURL, err := url.Parse(proxyStr)
		if err != nil {
			return nil, fmt.Errorf("invalid telegram proxy URL: %w", err)
		}
		c.Transport = &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		}
	}
	return &Client{
		token:   token,
		proxy:   proxy,
		client:  c,
		apiBase: DefaultAPIBase,
	}, nil
}

// SetAPIBase overrides the Bot API root (tests point this at an httptest server).
func (c *Client) SetAPIBase(base string) {
	c.apiBase = strings.TrimSuffix(base, "/")
}

// apiURL builds "<base>/bot<token>/<method>".
func (c *Client) apiURL(method string) string {
	return fmt.Sprintf("%s/bot%s/%s", c.apiBase, c.token, method)
}

// postJSON sends payload to a Bot API method and returns the decoded
// {"ok":bool,"result":...,"description":...} envelope.
func (c *Client) postJSON(ctx context.Context, method string, payload interface{}) (apiResponse, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return apiResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL(method), bytes.NewReader(b))
	if err != nil {
		return apiResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return apiResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return apiResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return apiResponse{}, &APIError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(body)}
	}
	var parsed apiResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return apiResponse{}, fmt.Errorf("telegram %s: decode response: %w", method, err)
	}
	if !parsed.Ok {
		return parsed, &APIError{StatusCode: resp.StatusCode, Status: resp.Status, Body: parsed.Description, Description: parsed.Description}
	}
	return parsed, nil
}

// apiResponse is the common Bot API envelope.
type apiResponse struct {
	Ok          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
}

// APIError is a non-OK answer from the Bot API.
type APIError struct {
	StatusCode  int
	Status      string
	Body        string
	Description string
}

func (e *APIError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("telegram API error: %s", e.Description)
	}
	return fmt.Sprintf("telegram API returned status: %s, body: %s", e.Status, e.Body)
}

// IsNotModified reports whether err is Telegram's "message is not modified"
// reply to editMessageText, which happens when the new text and keyboard are
// identical to the current ones. Callers treat it as success.
func IsNotModified(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if ae, ok := err.(*APIError); ok {
		apiErr = ae
	}
	if apiErr != nil {
		return strings.Contains(strings.ToLower(apiErr.Description), "message is not modified") ||
			strings.Contains(strings.ToLower(apiErr.Body), "message is not modified")
	}
	return strings.Contains(strings.ToLower(err.Error()), "message is not modified")
}

// SendMessage sends a text message to a specific chat ID.
func (c *Client) SendMessage(ctx context.Context, chatID, text string) error {
	return c.sendMessage(ctx, chatID, text, "")
}

// SendMessageHTML sends a message using Telegram HTML parse mode (<b>, <pre>, etc.).
func (c *Client) SendMessageHTML(ctx context.Context, chatID, html string) error {
	return c.sendMessage(ctx, chatID, html, "HTML")
}

func (c *Client) sendMessage(ctx context.Context, chatID, text, parseMode string) error {
	payload := map[string]interface{}{
		"chat_id": chatID,
		"text":    text,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	_, err := c.postJSON(ctx, "sendMessage", payload)
	return err
}

// ─── Inline keyboards and callbacks ─────────────────────────────────────────

// InlineKeyboardButton is one button of an inline keyboard.
type InlineKeyboardButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

// InlineKeyboard is a rows×columns grid of buttons.
type InlineKeyboard [][]InlineKeyboardButton

// replyMarkup is the wrapper Telegram expects in message payloads.
type replyMarkup struct {
	InlineKeyboard InlineKeyboard `json:"inline_keyboard"`
}

// Message is the subset of a Telegram message the bot needs.
type Message struct {
	MessageID      int      `json:"message_id"`
	Text           string   `json:"text"`
	Chat           Chat     `json:"chat"`
	ReplyToMessage *Message `json:"reply_to_message"`
	From           *User    `json:"from"`
}

// Chat represents a Telegram chat.
type Chat struct {
	ID int64 `json:"id"`
}

// User is the subset of a Telegram user the bot needs.
type User struct {
	ID int64 `json:"id"`
}

// CallbackQuery is an inline-button press.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

// Update represents a Telegram update.
type Update struct {
	UpdateID      int            `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

// SendMessageKeyboard sends an HTML message with an inline keyboard and
// returns the sent message (for its message_id).
func (c *Client) SendMessageKeyboard(ctx context.Context, chatID, text string, kb InlineKeyboard) (Message, error) {
	payload := map[string]interface{}{
		"chat_id":      chatID,
		"text":         text,
		"parse_mode":   "HTML",
		"reply_markup": replyMarkup{InlineKeyboard: kb},
	}
	res, err := c.postJSON(ctx, "sendMessage", payload)
	if err != nil {
		return Message{}, err
	}
	var m Message
	if err := json.Unmarshal(res.Result, &m); err != nil {
		return Message{}, fmt.Errorf("telegram sendMessage: decode message: %w", err)
	}
	return m, nil
}

// EditMessageText replaces the text and keyboard of a sent message.
func (c *Client) EditMessageText(ctx context.Context, chatID string, messageID int, text string, kb InlineKeyboard) error {
	payload := map[string]interface{}{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
		"parse_mode": "HTML",
	}
	if kb != nil {
		payload["reply_markup"] = replyMarkup{InlineKeyboard: kb}
	}
	_, err := c.postJSON(ctx, "editMessageText", payload)
	return err
}

// AnswerCallbackQuery stops the button's loading spinner. text, when set, is
// shown as a toast to the user who pressed the button.
func (c *Client) AnswerCallbackQuery(ctx context.Context, callbackID, text string) error {
	payload := map[string]interface{}{"callback_query_id": callbackID}
	if text != "" {
		payload["text"] = text
		payload["show_alert"] = false
	}
	_, err := c.postJSON(ctx, "answerCallbackQuery", payload)
	return err
}

// ForceReply asks the user to reply to the sent message.
func (c *Client) ForceReply() map[string]interface{} {
	return map[string]interface{}{"force_reply": true, "selective": true}
}

// SendMessageForceReply sends a plain message that forces a reply.
func (c *Client) SendMessageForceReply(ctx context.Context, chatID, text string) (Message, error) {
	payload := map[string]interface{}{
		"chat_id":      chatID,
		"text":         text,
		"reply_markup": c.ForceReply(),
	}
	res, err := c.postJSON(ctx, "sendMessage", payload)
	if err != nil {
		return Message{}, err
	}
	var m Message
	if err := json.Unmarshal(res.Result, &m); err != nil {
		return Message{}, fmt.Errorf("telegram sendMessage: decode message: %w", err)
	}
	return m, nil
}

// BotCommand is one entry of the Telegram command menu.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// SetMyCommands registers the bot's command menu (the list shown after typing
// "/" in a chat). It replaces the previous list, so pass the full menu.
func (c *Client) SetMyCommands(ctx context.Context, commands []BotCommand) error {
	payload := map[string]interface{}{
		"commands": commands,
		"scope":    map[string]string{"type": "default"},
	}
	_, err := c.postJSON(ctx, "setMyCommands", payload)
	return err
}

type getUpdatesResponse struct {
	Ok     bool     `json:"ok"`
	Result []Update `json:"result"`
}

// GetUpdates fetches updates using long-polling. It explicitly asks for both
// "message" and "callback_query" updates so inline-button presses are delivered.
func (c *Client) GetUpdates(ctx context.Context, offset int) ([]Update, error) {
	q := url.Values{}
	q.Set("offset", fmt.Sprintf("%d", offset))
	q.Set("timeout", "30")
	q.Set("allowed_updates", `["message","callback_query"]`)
	urlStr := c.apiURL("getUpdates") + "?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram getUpdates API returned status: %s", resp.Status)
	}

	var parsed getUpdatesResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if !parsed.Ok {
		return nil, fmt.Errorf("telegram getUpdates returned ok=false")
	}
	return parsed.Result, nil
}
