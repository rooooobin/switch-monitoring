package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// fakeBot records every Bot API call and replies with canned results.
type fakeBot struct {
	srv   *httptest.Server
	calls []botCall
	reply func(method string) (int, string)
}

type botCall struct {
	method string
	body   map[string]interface{}
	query  url.Values
}

func newFakeBot(t *testing.T, reply func(method string) (int, string)) (*fakeBot, *Client) {
	f := &fakeBot{reply: reply}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// path is /bot<token>/<method>
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 3)
		method := parts[len(parts)-1]
		var body map[string]interface{}
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			if len(b) > 0 {
				_ = json.Unmarshal(b, &body)
			}
		}
		f.calls = append(f.calls, botCall{method: method, body: body, query: r.URL.Query()})
		code, resp := f.reply(method)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(f.srv.Close)
	c, err := NewClient("TOKEN", "")
	if err != nil {
		t.Fatal(err)
	}
	c.SetAPIBase(f.srv.URL)
	return f, c
}

func lastCall(f *fakeBot, method string) botCall {
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].method == method {
			return f.calls[i]
		}
	}
	return botCall{}
}

func ok(result string) func(string) (int, string) {
	return func(string) (int, string) { return 200, `{"ok":true,"result":` + result + `}` }
}

func TestGetUpdates_IncludesAllowedUpdates(t *testing.T) {
	f, c := newFakeBot(t, func(method string) (int, string) {
		if method != "getUpdates" {
			t.Fatalf("unexpected method %s", method)
		}
		return 200, `{"ok":true,"result":[{"update_id":10,"callback_query":{"id":"cb1","data":"dv:o:aabbccddeeff","message":{"message_id":5,"chat":{"id":42},"text":"x"}}},{"update_id":11,"message":{"message_id":6,"text":"/devices","chat":{"id":42},"reply_to_message":{"message_id":5,"chat":{"id":42},"text":"y"}}}]}`
	})
	ups, err := c.GetUpdates(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	call := lastCall(f, "getUpdates")
	if got := call.query.Get("allowed_updates"); got != `["message","callback_query"]` {
		t.Fatalf("allowed_updates = %q", got)
	}
	if call.query.Get("timeout") != "30" || call.query.Get("offset") != "10" {
		t.Fatalf("query = %v", call.query)
	}
	if !strings.Contains(f.srv.URL+"/", "/") || !strings.HasSuffix(c.apiURL("getUpdates"), "/botTOKEN/getUpdates") {
		t.Fatalf("url shape = %s", c.apiURL("getUpdates"))
	}
	if len(ups) != 2 {
		t.Fatalf("updates = %d", len(ups))
	}
	cb := ups[0].CallbackQuery
	if cb == nil || cb.ID != "cb1" || cb.Data != "dv:o:aabbccddeeff" || cb.Message.Chat.ID != 42 || cb.Message.MessageID != 5 {
		t.Fatalf("callback not decoded: %+v", cb)
	}
	m := ups[1].Message
	if m == nil || m.ReplyToMessage == nil || m.ReplyToMessage.MessageID != 5 || m.Text != "/devices" {
		t.Fatalf("reply_to_message not decoded: %+v", m)
	}
}

func TestGetUpdates_APIError(t *testing.T) {
	_, c := newFakeBot(t, func(string) (int, string) { return 409, `{"ok":false,"description":"Conflict"}` })
	if _, err := c.GetUpdates(context.Background(), 0); err == nil {
		t.Fatal("expected error on non-200")
	}
	_, c2 := newFakeBot(t, func(string) (int, string) { return 200, `{"ok":false}` })
	if _, err := c2.GetUpdates(context.Background(), 0); err == nil {
		t.Fatal("expected error on ok=false")
	}
}

func TestSendMessageKeyboard_PayloadAndMessageID(t *testing.T) {
	f, c := newFakeBot(t, ok(`{"message_id":77,"chat":{"id":42}}`))
	kb := InlineKeyboard{
		{{Text: "🚫 断网", CallbackData: "dv:b:aabbccddeeff"}, {Text: "⏱ 30分钟", CallbackData: "dv:t:aabbccddeeff:30"}},
		{{Text: "✏️ 改名", CallbackData: "dv:r:aabbccddeeff"}},
	}
	m, err := c.SendMessageKeyboard(context.Background(), "42", "<b>hi</b>", kb)
	if err != nil {
		t.Fatal(err)
	}
	if m.MessageID != 77 || m.Chat.ID != 42 {
		t.Fatalf("message = %+v", m)
	}
	call := lastCall(f, "sendMessage")
	if call.body["parse_mode"] != "HTML" || call.body["chat_id"] != "42" || call.body["text"] != "<b>hi</b>" {
		t.Fatalf("payload = %#v", call.body)
	}
	rm, _ := call.body["reply_markup"].(map[string]interface{})
	ik, _ := rm["inline_keyboard"].([]interface{})
	if len(ik) != 2 {
		t.Fatalf("keyboard rows = %d", len(ik))
	}
	row0, _ := ik[0].([]interface{})
	if len(row0) != 2 {
		t.Fatalf("row0 = %v", row0)
	}
	b0, _ := row0[0].(map[string]interface{})
	if b0["text"] != "🚫 断网" || b0["callback_data"] != "dv:b:aabbccddeeff" {
		t.Fatalf("button = %#v", b0)
	}
	// A URL-only button must not carry an empty callback_data.
	if _, err := c.SendMessageKeyboard(context.Background(), "42", "x", InlineKeyboard{{{Text: "open", URL: "https://x"}}}); err != nil {
		t.Fatal(err)
	}
	call = lastCall(f, "sendMessage")
	b, _ := json.Marshal(call.body["reply_markup"])
	if strings.Contains(string(b), "callback_data") {
		t.Fatalf("url button should omit callback_data: %s", b)
	}
}

func TestEditMessageText_PayloadAndNotModified(t *testing.T) {
	f, c := newFakeBot(t, func(method string) (int, string) {
		if method == "editMessageText" {
			return 400, `{"ok":false,"error_code":400,"description":"Bad Request: message is not modified"}`
		}
		return 200, `{"ok":true,"result":{}}`
	})
	err := c.EditMessageText(context.Background(), "42", 77, "new", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsNotModified(err) {
		t.Fatalf("expected IsNotModified, got %v", err)
	}
	call := lastCall(f, "editMessageText")
	if call.body["message_id"] != float64(77) || call.body["parse_mode"] != "HTML" || call.body["text"] != "new" {
		t.Fatalf("payload = %#v", call.body)
	}
	if _, has := call.body["reply_markup"]; has {
		t.Fatal("nil keyboard should omit reply_markup")
	}

	// Other errors are not "not modified".
	_, c2 := newFakeBot(t, func(string) (int, string) {
		return 400, `{"ok":false,"description":"Bad Request: message to edit not found"}`
	})
	err = c2.EditMessageText(context.Background(), "42", 1, "x", InlineKeyboard{{{Text: "a", CallbackData: "b"}}})
	if err == nil || IsNotModified(err) {
		t.Fatalf("unrelated error misclassified: %v", err)
	}
	if IsNotModified(nil) {
		t.Fatal("nil is not not-modified")
	}
}

func TestAnswerCallbackQuery(t *testing.T) {
	f, c := newFakeBot(t, ok(`true`))
	if err := c.AnswerCallbackQuery(context.Background(), "cb1", ""); err != nil {
		t.Fatal(err)
	}
	call := lastCall(f, "answerCallbackQuery")
	if call.body["callback_query_id"] != "cb1" {
		t.Fatalf("payload = %#v", call.body)
	}
	if _, has := call.body["text"]; has {
		t.Fatal("empty text must be omitted")
	}
	if err := c.AnswerCallbackQuery(context.Background(), "cb2", "done"); err != nil {
		t.Fatal(err)
	}
	call = lastCall(f, "answerCallbackQuery")
	if call.body["text"] != "done" || call.body["show_alert"] != false {
		t.Fatalf("payload = %#v", call.body)
	}
}

func TestSendMessageForceReply(t *testing.T) {
	f, c := newFakeBot(t, ok(`{"message_id":9,"chat":{"id":42}}`))
	m, err := c.SendMessageForceReply(context.Background(), "42", "reply with a name")
	if err != nil {
		t.Fatal(err)
	}
	if m.MessageID != 9 {
		t.Fatalf("message = %+v", m)
	}
	call := lastCall(f, "sendMessage")
	rm, _ := call.body["reply_markup"].(map[string]interface{})
	if rm["force_reply"] != true || rm["selective"] != true {
		t.Fatalf("reply_markup = %#v", call.body["reply_markup"])
	}
	if _, has := call.body["parse_mode"]; has {
		t.Fatal("force-reply prompt is plain text")
	}
}

func TestSendMessage_SimpleAndError(t *testing.T) {
	f, c := newFakeBot(t, ok(`{"message_id":1}`))
	if err := c.SendMessage(context.Background(), "42", "hi"); err != nil {
		t.Fatal(err)
	}
	call := lastCall(f, "sendMessage")
	if _, has := call.body["parse_mode"]; has {
		t.Fatal("plain send must not set parse_mode")
	}
	if err := c.SendMessageHTML(context.Background(), "42", "<b>hi</b>"); err != nil {
		t.Fatal(err)
	}
	if lastCall(f, "sendMessage").body["parse_mode"] != "HTML" {
		t.Fatal("HTML parse mode missing")
	}

	_, c2 := newFakeBot(t, func(string) (int, string) { return 400, `{"ok":false,"description":"Bad Request: chat not found"}` })
	err := c2.SendMessageHTML(context.Background(), "x", "y")
	if err == nil || !strings.Contains(err.Error(), "chat not found") {
		t.Fatalf("error = %v", err)
	}
}

func TestSetMyCommands(t *testing.T) {
	f, c := newFakeBot(t, ok(`true`))
	if err := c.SetMyCommands(context.Background(), []BotCommand{{Command: "devices", Description: "x"}}); err != nil {
		t.Fatal(err)
	}
	call := lastCall(f, "setMyCommands")
	scope, _ := call.body["scope"].(map[string]interface{})
	if scope["type"] != "default" {
		t.Fatalf("scope = %#v", call.body["scope"])
	}
	// ok=false must surface as an error.
	_, c2 := newFakeBot(t, func(string) (int, string) { return 200, `{"ok":false,"description":"nope"}` })
	if err := c2.SetMyCommands(context.Background(), nil); err == nil {
		t.Fatal("expected error on ok=false")
	}
}

func TestNewClient_ProxyAndBadProxy(t *testing.T) {
	c, err := NewClient("T", "http://localhost:7890")
	if err != nil {
		t.Fatal(err)
	}
	if c.proxy != "http://localhost:7890" || c.apiBase != DefaultAPIBase {
		t.Fatalf("client = %+v", c)
	}
	if _, err := NewClient("T", "://bad"); err == nil {
		t.Fatal("expected proxy parse error")
	}
}
