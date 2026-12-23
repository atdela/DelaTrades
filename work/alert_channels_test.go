package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type telegramCall struct {
	chat string
	text string
}

type larkCall struct {
	text string
}

func newAlertChannelApp(t *testing.T) (*application, *httptest.Server, *[]telegramCall, *httptest.Server, *[]larkCall) {
	t.Helper()
	a, _ := customApp(t)
	tgCalls := []telegramCall{}
	larkCalls := []larkCall{}
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botTEST/sendMessage" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tgCalls = append(tgCalls, telegramCall{body.ChatID, body.Text})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	lark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MsgType string `json:"msg_type"`
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		larkCalls = append(larkCalls, larkCall{body.Content.Text})
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	oldBase := telegramAPIBase
	telegramAPIBase = tg.URL
	t.Cleanup(func() { telegramAPIBase = oldBase })
	a.webhookHTTP = tg.Client()
	a.spawn = func(f func()) { f() }
	a.post = func(f func()) { f() }
	a.notifyDesktop = func(title, body string) {}
	a.set.AlertTelegramBotToken = "TEST"
	a.set.AlertTelegramChatID = "42"
	a.set.AlertLarkWebhook = lark.URL
	t.Cleanup(func() { tg.Close(); lark.Close() })
	return a, tg, &tgCalls, lark, &larkCalls
}

func findAlert(a *application, id int64) *priceAlert {
	for i := range a.set.Alerts {
		if a.set.Alerts[i].ID == id {
			return &a.set.Alerts[i]
		}
	}
	return nil
}

func TestAlertTelegramLark(t *testing.T) {
	a, _, tgCalls, _, larkCalls := newAlertChannelApp(t)
	al := priceAlert{ID: 1, Symbol: "BTCUSDT", Price: 100, Cond: "up", Telegram: true, Lark: true}
	a.set.Alerts = append(a.set.Alerts, al)
	a.fireAlert(al, 0, 0, "Breakout", time.Now())
	got := findAlert(a, 1)
	if got == nil {
		t.Fatal("alert not found")
	}
	if len(*tgCalls) != 1 || (*tgCalls)[0].chat != "42" || (*tgCalls)[0].text != "Breakout" {
		t.Fatalf("telegram calls = %+v", *tgCalls)
	}
	if len(*larkCalls) != 1 || (*larkCalls)[0].text != "Breakout" {
		t.Fatalf("lark calls = %+v", *larkCalls)
	}
	if got.TelegramErr != "" || got.LarkErr != "" {
		t.Fatalf("unexpected channel errors: telegram=%q lark=%q", got.TelegramErr, got.LarkErr)
	}
}

func TestAlertChannelsMissingConfig(t *testing.T) {
	a, _, _, _, _ := newAlertChannelApp(t)
	a.set.AlertTelegramBotToken = ""
	a.set.AlertTelegramChatID = ""
	al := priceAlert{ID: 2, Symbol: "BTCUSDT", Price: 100, Cond: "up", Telegram: true, Lark: true}
	a.set.Alerts = append(a.set.Alerts, al)
	a.fireAlert(al, 0, 0, "Breakout", time.Now())
	got := findAlert(a, 2)
	if got == nil {
		t.Fatal("alert not found")
	}
	if !strings.Contains(got.TelegramErr, "未配置") {
		t.Fatalf("expected Telegram missing-config error, got %q", got.TelegramErr)
	}
	if got.LarkErr != "" {
		t.Fatalf("expected Lark to send, got error %q", got.LarkErr)
	}
}

func TestAlertChannelsDisabled(t *testing.T) {
	a, _, tgCalls, _, larkCalls := newAlertChannelApp(t)
	al := priceAlert{ID: 3, Symbol: "BTCUSDT", Price: 100, Cond: "up"}
	a.set.Alerts = append(a.set.Alerts, al)
	a.fireAlert(al, 0, 0, "Breakout", time.Now())
	got := findAlert(a, 3)
	if got == nil {
		t.Fatal("alert not found")
	}
	if len(*tgCalls) != 0 || len(*larkCalls) != 0 {
		t.Fatalf("disabled channels sent: telegram=%d lark=%d", len(*tgCalls), len(*larkCalls))
	}
	if got.TelegramErr != "" || got.LarkErr != "" {
		t.Fatalf("disabled channels recorded errors: %q / %q", got.TelegramErr, got.LarkErr)
	}
}

func TestAlertChannelsTruncate(t *testing.T) {
	a, _, tgCalls, _, larkCalls := newAlertChannelApp(t)
	long := strings.Repeat("x", 5000)
	al := priceAlert{ID: 4, Symbol: "BTCUSDT", Price: 100, Cond: "up", Telegram: true, Lark: true}
	a.set.Alerts = append(a.set.Alerts, al)
	a.fireAlert(al, 0, 0, long, time.Now())
	got := findAlert(a, 4)
	if got == nil {
		t.Fatal("alert not found")
	}
	if len(*tgCalls) != 1 || utf8.RuneCountInString((*tgCalls)[0].text) > 4096 {
		t.Fatalf("telegram text not truncated: %d runes", utf8.RuneCountInString((*tgCalls)[0].text))
	}
	if len(*larkCalls) != 1 || utf8.RuneCountInString((*larkCalls)[0].text) > 4000 {
		t.Fatalf("lark text not truncated: %d runes", utf8.RuneCountInString((*larkCalls)[0].text))
	}
	if got.TelegramErr != "" || got.LarkErr != "" {
		t.Fatalf("unexpected channel errors: telegram=%q lark=%q", got.TelegramErr, got.LarkErr)
	}
}

func TestAlertEditClearsChannelErrors(t *testing.T) {
	al := priceAlert{ID: 5, Symbol: "BTCUSDT", Price: 100, Cond: "up", Telegram: true, Lark: true,
		TelegramErr: "old telegram", LarkErr: "old lark"}
	f := &alertForm{telegram: true, lark: true}
	if !f.fill(&al, time.Now()) {
		t.Fatal("fill failed")
	}
	if al.TelegramErr != "" || al.LarkErr != "" {
		t.Fatalf("editing left channel errors: %q / %q", al.TelegramErr, al.LarkErr)
	}
}

func TestAlertSettingsChangeClearsChannelErrors(t *testing.T) {
	a, _ := customApp(t)
	al := priceAlert{ID: 6, Symbol: "BTCUSDT", Price: 100, Cond: "up", Telegram: true, Lark: true,
		TelegramErr: "old telegram", LarkErr: "old lark"}
	a.set.Alerts = append(a.set.Alerts, al)
	a.clearAlertChannelErrors("telegram")
	got := findAlert(a, 6)
	if got == nil {
		t.Fatal("alert not found")
	}
	if got.TelegramErr != "" {
		t.Fatalf("Telegram error not cleared: %q", got.TelegramErr)
	}
	if got.LarkErr != "old lark" {
		t.Fatalf("Lark error should remain: %q", got.LarkErr)
	}
}

func TestAlertChannelErrorsRedactSecrets(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := closed.URL
	closed.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = url
	t.Cleanup(func() { telegramAPIBase = oldBase })

	if err := sendTelegram(&http.Client{Timeout: time.Second}, "SUPERSECRET", "42", "x"); err == nil ||
		strings.Contains(err.Error(), "SUPERSECRET") || strings.Contains(err.Error(), url) {
		t.Fatalf("telegram error leaked secret/URL: %v", err)
	}
	hook := url + "/hookSECRET"
	if err := sendLark(&http.Client{Timeout: time.Second}, hook, "x"); err == nil ||
		strings.Contains(err.Error(), "hookSECRET") || strings.Contains(err.Error(), url) {
		t.Fatalf("lark error leaked webhook/URL: %v", err)
	}
	got := redactErr(errors.New("boom SUPERSECRET "+hook), "SUPERSECRET", hook)
	if strings.Contains(got.Error(), "SUPERSECRET") || strings.Contains(got.Error(), "hookSECRET") {
		t.Fatalf("redactErr leaked secret: %q", got.Error())
	}
}
