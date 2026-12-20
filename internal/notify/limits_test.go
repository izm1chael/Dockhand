package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDiscordTruncatesEmbedFields(t *testing.T) {
	payloads := make(chan map[string]interface{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf(invalidPayloadMsg, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payloads <- payload
		w.WriteHeader(200)
	}))
	defer server.Close()

	d := &Discord{WebhookURL: server.URL}
	if err := d.Send(context.Background(), strings.Repeat("t", 300), strings.Repeat("m", 5000)); err != nil {
		t.Fatalf("discord send failed: %v", err)
	}
	payload := <-payloads
	embeds, ok := payload["embeds"].([]interface{})
	if !ok || len(embeds) == 0 {
		t.Fatalf("expected embeds, got %v", payload)
	}
	embed := embeds[0].(map[string]interface{})
	if got := utf8.RuneCountInString(embed["title"].(string)); got != discordMaxTitle {
		t.Fatalf("expected title truncated to %d, got %d", discordMaxTitle, got)
	}
	if got := utf8.RuneCountInString(embed["description"].(string)); got != discordMaxDescription {
		t.Fatalf("expected description truncated to %d, got %d", discordMaxDescription, got)
	}
}

func TestTeamsTruncatesFields(t *testing.T) {
	payloads := make(chan map[string]interface{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf(invalidPayloadMsg, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payloads <- payload
		w.WriteHeader(200)
	}))
	defer server.Close()

	svc := &Teams{WebhookURL: server.URL}
	if err := svc.Send(context.Background(), strings.Repeat("t", 600), strings.Repeat("m", 3000)); err != nil {
		t.Fatalf("teams send failed: %v", err)
	}
	payload := <-payloads
	sections, ok := payload["sections"].([]interface{})
	if !ok || len(sections) == 0 {
		t.Fatalf("expected sections, got %v", payload)
	}
	section := sections[0].(map[string]interface{})
	if got := utf8.RuneCountInString(section["activityTitle"].(string)); got != teamsMaxTitle {
		t.Fatalf("expected title truncated to %d, got %d", teamsMaxTitle, got)
	}
	if got := utf8.RuneCountInString(section["activityText"].(string)); got != teamsMaxText {
		t.Fatalf("expected text truncated to %d, got %d", teamsMaxText, got)
	}
}

func TestTelegramEscapesHTML(t *testing.T) {
	payloads := make(chan map[string]string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf(invalidPayloadMsg, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payloads <- payload
		w.WriteHeader(200)
	}))
	defer server.Close()

	old := telegramAPIBase
	telegramAPIBase = server.URL
	defer func() { telegramAPIBase = old }()

	tg := &Telegram{BotToken: "tok", ChatID: "123"}
	if err := tg.Send(context.Background(), "<b>Title & stuff</b>", "5 < 6 & 7 > 4"); err != nil {
		t.Fatalf("telegram send failed: %v", err)
	}
	payload := <-payloads
	want := "<b>&lt;b&gt;Title &amp; stuff&lt;/b&gt;</b>\n5 &lt; 6 &amp; 7 &gt; 4"
	if payload["text"] != want {
		t.Fatalf("expected %q, got %q", want, payload["text"])
	}
}

func TestTelegramTruncatesToLimit(t *testing.T) {
	payloads := make(chan map[string]string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf(invalidPayloadMsg, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payloads <- payload
		w.WriteHeader(200)
	}))
	defer server.Close()

	old := telegramAPIBase
	telegramAPIBase = server.URL
	defer func() { telegramAPIBase = old }()

	tg := &Telegram{BotToken: "tok", ChatID: "123"}
	if err := tg.Send(context.Background(), "T", strings.Repeat("m", 5000)); err != nil {
		t.Fatalf("telegram send failed: %v", err)
	}
	text := (<-payloads)["text"]
	if got := utf8.RuneCountInString(text); got > telegramMaxText {
		t.Fatalf("expected at most %d runes, got %d", telegramMaxText, got)
	}
	if !strings.HasPrefix(text, "<b>T</b>\n") {
		t.Fatalf("expected escaped title prefix, got %q", text[:20])
	}
}

func TestTruncateEscapedKeepsEntitiesWhole(t *testing.T) {
	if got := truncateEscaped("abc&amp;def", 6); got != "abc" {
		t.Fatalf("expected partial entity to be dropped, got %q", got)
	}
	if got := truncateEscaped("abc&amp;def", 8); got != "abc&amp;" {
		t.Fatalf("expected complete entity to be kept, got %q", got)
	}
}
