package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	t.Setenv("ADMIN_CHAT_ID", "")
	_, err := Load()
	if err == nil {
		t.Fatal("ожидалась ошибка из-за пустых обязательных настроек")
	}
	if !strings.Contains(err.Error(), "TELEGRAM_BOT_TOKEN") || !strings.Contains(err.Error(), "ADMIN_CHAT_ID") {
		t.Errorf("в ошибке нет имён обязательных переменных: %v", err)
	}

	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")
	t.Setenv("TELEGRAM_CHANNEL_ID", "-100777")
	t.Setenv("TOPIC", "наука")
	t.Setenv("RSS_FEEDS", "https://a.example/rss, https://b.example/atom")
	t.Setenv("MAX_NEWS", "3")
	t.Setenv("RUN_INTERVAL", "30m")
	t.Setenv("MAX_AGE", "24h")
	t.Setenv("SOURCE_WEIGHTS", "habr.com=1.5, Хабр = 1.2")
	t.Setenv("SEARCH_FEEDS", "https://search.example/rss?q={query}&lang=ru, https://other.example/find?text={query}")
	t.Setenv("FETCH_ARTICLES", "false")
	t.Setenv("STATE_FILE", "var/state.json")
	t.Setenv("LLM_API_KEY", "   ")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.BotToken != "123:abc" || cfg.AdminID != 42 || cfg.ChannelID != -100777 {
		t.Errorf("неожиданные Telegram-настройки: %+v", cfg)
	}
	if cfg.Topic != "наука" || cfg.MaxNews != 3 || cfg.StateFile != "var/state.json" {
		t.Errorf("неожиданные настройки агента: %+v", cfg)
	}
	if len(cfg.Feeds) != 2 || cfg.Feeds[1] != "https://b.example/atom" {
		t.Errorf("Feeds = %q", cfg.Feeds)
	}
	if cfg.Interval != 30*time.Minute || cfg.MaxAge != 24*time.Hour {
		t.Errorf("Interval = %s, MaxAge = %s", cfg.Interval, cfg.MaxAge)
	}
	if len(cfg.SourceWeights) != 2 || cfg.SourceWeights["habr.com"] != 1.5 || cfg.SourceWeights["хабр"] != 1.2 {
		t.Errorf("SourceWeights = %v", cfg.SourceWeights)
	}
	if len(cfg.SearchFeeds) != 2 || cfg.SearchFeeds[1] != "https://other.example/find?text={query}" {
		t.Errorf("SearchFeeds = %q", cfg.SearchFeeds)
	}
	if cfg.FetchArticles {
		t.Error("FETCH_ARTICLES=false не применился")
	}
	if cfg.LLMAPIKey != "" || cfg.LLMModel != "gpt-4o-mini" || cfg.LLMBaseURL != "https://api.openai.com/v1" {
		t.Errorf("настройки LLM по умолчанию неверны: %+v", cfg)
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")
	for _, key := range []string{
		"TELEGRAM_CHANNEL_ID", "TOPIC", "RSS_FEEDS", "SEARCH_FEEDS", "MAX_NEWS",
		"RUN_INTERVAL", "MAX_AGE", "SOURCE_WEIGHTS", "FETCH_ARTICLES",
		"STATE_FILE", "LLM_API_KEY", "LLM_BASE_URL", "LLM_MODEL",
	} {
		t.Setenv(key, "")
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Topic != "технологии" || cfg.MaxNews != 5 || cfg.StateFile != "data/state.json" {
		t.Errorf("неожиданные значения по умолчанию: %+v", cfg)
	}
	if len(cfg.Feeds) != 2 || cfg.ChannelID != 0 || cfg.Interval != 0 {
		t.Errorf("неожиданные значения по умолчанию: %+v", cfg)
	}
	if cfg.MaxAge != 72*time.Hour || len(cfg.SourceWeights) != 0 {
		t.Errorf("неожиданные значения по умолчанию: %+v", cfg)
	}
	if len(cfg.SearchFeeds) != 1 || !strings.Contains(cfg.SearchFeeds[0], "news.google.com") || !strings.Contains(cfg.SearchFeeds[0], "{query}") {
		t.Errorf("SearchFeeds по умолчанию = %q", cfg.SearchFeeds)
	}
	if !cfg.FetchArticles {
		t.Error("по умолчанию извлечение статей должно быть включено")
	}
}

func TestLoadDisablesSearchFeeds(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")
	t.Setenv("SEARCH_FEEDS", "off")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.SearchFeeds) != 0 {
		t.Errorf("SearchFeeds = %q, ожидалось отключение через off", cfg.SearchFeeds)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")
	t.Setenv("TELEGRAM_CHANNEL_ID", "@channel")
	t.Setenv("MAX_NEWS", "0")
	t.Setenv("RUN_INTERVAL", "часто")
	t.Setenv("MAX_AGE", "-1h")
	t.Setenv("SOURCE_WEIGHTS", "habr.com=abc")
	t.Setenv("SEARCH_FEEDS", "https://example.com/rss")
	t.Setenv("FETCH_ARTICLES", "может")

	_, err := Load()
	if err == nil {
		t.Fatal("ожидалась ошибка валидации")
	}
	for _, want := range []string{"TELEGRAM_CHANNEL_ID", "MAX_NEWS", "RUN_INTERVAL", "MAX_AGE", "SOURCE_WEIGHTS", "SEARCH_FEEDS", "FETCH_ARTICLES"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("в ошибке нет %s: %v", want, err)
		}
	}
}
