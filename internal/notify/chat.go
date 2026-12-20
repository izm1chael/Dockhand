package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Provider message limits, in characters.
const (
	discordMaxTitle       = 256
	discordMaxDescription = 4096
	teamsMaxTitle         = 500
	teamsMaxText          = 2000
	telegramMaxText       = 4096
)

// truncateRunes shortens s to at most limit runes.
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return string(r[:limit])
}

// truncateEscaped shortens already HTML-escaped text without cutting an entity in half.
func truncateEscaped(s string, limit int) string {
	out := truncateRunes(s, limit)
	if i := strings.LastIndex(out, "&"); i >= 0 && !strings.Contains(out[i:], ";") {
		out = out[:i]
	}
	return out
}

// --- Slack ---

// Slack sends notifications to a Slack workspace using an incoming webhook.
type Slack struct{ WebhookURL string }

// Name returns the notifier name.
func (s *Slack) Name() string { return "Slack" }

// Send sends a notification via the Slack webhook configured for this notifier.
func (s *Slack) Send(ctx context.Context, title, message string) error {
	payload := map[string]string{"text": fmt.Sprintf("*%s*\n%s", title, message)}
	return postJSON(ctx, s.WebhookURL, payload)
}

// --- Discord ---

// Discord sends notifications to a Discord channel via webhook.
type Discord struct{ WebhookURL string }

// Name returns the notifier name.
func (d *Discord) Name() string { return "Discord" }

// Send sends a notification to Discord using the configured webhook.
func (d *Discord) Send(ctx context.Context, title, message string) error {
	payload := map[string]interface{}{
		"username": "Dockhand",
		"embeds": []map[string]interface{}{{
			"title":       truncateRunes(title, discordMaxTitle),
			"description": truncateRunes(message, discordMaxDescription),
			"color":       3447003,
			"timestamp":   time.Now().Format(time.RFC3339),
		}},
	}
	return postJSON(ctx, d.WebhookURL, payload)
}

// --- Teams ---

// Teams sends notifications to Microsoft Teams using an incoming webhook.
type Teams struct{ WebhookURL string }

// Name returns the notifier name.
func (t *Teams) Name() string { return "Teams" }

// Send sends a notification to Microsoft Teams using the configured webhook.
func (t *Teams) Send(ctx context.Context, title, message string) error {
	title = truncateRunes(title, teamsMaxTitle)
	message = truncateRunes(message, teamsMaxText)
	payload := map[string]interface{}{"@type": "MessageCard", "@context": "http://schema.org/extensions", "themeColor": "0076D7", "summary": title, "sections": []map[string]string{{"activityTitle": title, "activityText": message}}}
	return postJSON(ctx, t.WebhookURL, payload)
}

// --- Telegram ---

var telegramAPIBase = "https://api.telegram.org"

// Telegram sends messages using the Telegram Bot API.
// It implements the notifier interface used by the notify package.
type Telegram struct{ BotToken, ChatID string }

// Name returns the notifier name.
func (t *Telegram) Name() string { return "Telegram" }

// Send sends a message via the Telegram Bot API.
func (t *Telegram) Send(ctx context.Context, title, message string) error {
	apiURL := fmt.Sprintf("%s/bot%s/sendMessage", telegramAPIBase, t.BotToken)
	payload := map[string]string{"chat_id": t.ChatID, "text": telegramText(title, message), "parse_mode": "HTML"}
	return postJSON(ctx, apiURL, payload)
}

// telegramText escapes title and message for Telegram's HTML parse mode and
// keeps the result within the 4096-character message limit without leaving
// unclosed tags or half-written entities.
func telegramText(title, message string) string {
	escTitle := html.EscapeString(title)
	escMessage := html.EscapeString(message)
	// Reserve room for the bold tags and the newline separator.
	budget := telegramMaxText - len("<b>") - len("</b>") - len("\n")
	if utf8.RuneCountInString(escTitle) > budget {
		escTitle = truncateEscaped(escTitle, budget)
		escMessage = ""
	} else {
		escMessage = truncateEscaped(escMessage, budget-utf8.RuneCountInString(escTitle))
	}
	text := "<b>" + escTitle + "</b>"
	if escMessage != "" {
		text += "\n" + escMessage
	}
	return text
}

// --- Mastodon ---

// Mastodon posts statuses to a Mastodon instance using its REST API.
type Mastodon struct{ ServerURL, AccessToken string }

// Name returns the notifier name.
func (m *Mastodon) Name() string { return "Mastodon" }

// Send posts a status to the configured Mastodon instance.
func (m *Mastodon) Send(ctx context.Context, title, message string) error {
	endpoint := fmt.Sprintf("%s/api/v1/statuses", strings.TrimRight(m.ServerURL, "/"))
	payload := map[string]string{"status": fmt.Sprintf("%s\n\n%s", title, message), "visibility": "private"}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.AccessToken)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return &httpStatusError{code: resp.StatusCode}
	}
	return nil
}
