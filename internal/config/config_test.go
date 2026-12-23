package config

import (
	"os"
	"path/filepath"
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
	t.Setenv("PROMPT_STYLE", "analytics")
	t.Setenv("PROMPT_FILE", "")
	t.Setenv("LLM_TEMPERATURE", "0.7")
	t.Setenv("LLM_REWRITE_MODEL", "rewrite-mini")
	t.Setenv("LLM_REWRITE_TEMPERATURE", "0.95")
	t.Setenv("LLM_TIMEOUT", "20s")
	t.Setenv("LLM_RETRIES", "4")
	t.Setenv("LLM_PRICE_INPUT", "1.25")
	t.Setenv("LLM_PRICE_OUTPUT", "5")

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
	if cfg.PromptStyle != "analytics" || !strings.Contains(cfg.Prompt, "аналитического") {
		t.Errorf("стиль канала не применился: style=%q prompt=%q", cfg.PromptStyle, cfg.Prompt)
	}
	if cfg.PromptFile != "" {
		t.Errorf("PromptFile = %q, ожидалось пусто", cfg.PromptFile)
	}
	if cfg.LLMTemperature != 0.7 || cfg.LLMRewriteTemperature != 0.95 || cfg.LLMRewriteModel != "rewrite-mini" {
		t.Errorf("настройки LLM не применились: %+v", cfg)
	}
	if cfg.LLMTimeout != 20*time.Second || cfg.LLMRetries != 4 {
		t.Errorf("таймаут/повторы LLM = %s/%d", cfg.LLMTimeout, cfg.LLMRetries)
	}
	if cfg.LLMPriceInput != 1.25 || cfg.LLMPriceOutput != 5 {
		t.Errorf("цены LLM = %v/%v", cfg.LLMPriceInput, cfg.LLMPriceOutput)
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")
	for _, key := range []string{
		"TELEGRAM_CHANNEL_ID", "TOPIC", "RSS_FEEDS", "SEARCH_FEEDS", "MAX_NEWS",
		"RUN_INTERVAL", "MAX_AGE", "SOURCE_WEIGHTS", "FETCH_ARTICLES",
		"STATE_FILE", "LLM_API_KEY", "LLM_BASE_URL", "LLM_MODEL",
		"PROMPT_STYLE", "PROMPT_FILE", "LLM_TEMPERATURE", "LLM_REWRITE_MODEL",
		"LLM_REWRITE_TEMPERATURE", "LLM_TIMEOUT", "LLM_RETRIES",
		"LLM_PRICE_INPUT", "LLM_PRICE_OUTPUT",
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
	if cfg.PromptStyle != "digest" || !strings.Contains(cfg.Prompt, "редактор новостного Telegram-канала") {
		t.Errorf("стиль по умолчанию неверен: style=%q prompt=%q", cfg.PromptStyle, cfg.Prompt)
	}
	if cfg.LLMTemperature != 0.4 || cfg.LLMRewriteTemperature != 0.8 {
		t.Errorf("температуры по умолчанию = %v/%v", cfg.LLMTemperature, cfg.LLMRewriteTemperature)
	}
	if cfg.LLMRewriteModel != "gpt-4o-mini" || cfg.LLMTimeout != 60*time.Second || cfg.LLMRetries != 2 {
		t.Errorf("настройки LLM по умолчанию = %+v", cfg)
	}
	if cfg.LLMPriceInput != 0 || cfg.LLMPriceOutput != 0 {
		t.Errorf("цены LLM по умолчанию = %v/%v", cfg.LLMPriceInput, cfg.LLMPriceOutput)
	}
}

func TestLoadPromptFileOverride(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")
	t.Setenv("PROMPT_STYLE", "short")
	promptPath := filepath.Join(t.TempDir(), "prompt.txt")
	custom := "Ты редактор канала про космос. Пиши коротко и только по фактам."
	if err := os.WriteFile(promptPath, []byte("  "+custom+"\n"), 0o600); err != nil {
		t.Fatalf("запись промпта: %v", err)
	}
	t.Setenv("PROMPT_FILE", promptPath)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PromptStyle != "short" || cfg.Prompt != custom {
		t.Errorf("PromptStyle=%q Prompt=%q, ожидался свой промпт для стиля short", cfg.PromptStyle, cfg.Prompt)
	}
	if cfg.PromptFile != promptPath {
		t.Errorf("PromptFile = %q", cfg.PromptFile)
	}
}

func TestLoadRejectsBadPromptSettings(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("ADMIN_CHAT_ID", "42")

	t.Setenv("PROMPT_STYLE", "unknown")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PROMPT_STYLE") {
		t.Errorf("неизвестный стиль должен отклоняться: %v", err)
	}

	t.Setenv("PROMPT_STYLE", "digest")
	t.Setenv("PROMPT_FILE", filepath.Join(t.TempDir(), "missing.txt"))
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "PROMPT_FILE") {
		t.Errorf("отсутствующий файл промпта должен отклоняться: %v", err)
	}

	emptyPath := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(emptyPath, []byte(" \n"), 0o600); err != nil {
		t.Fatalf("запись промпта: %v", err)
	}
	t.Setenv("PROMPT_FILE", emptyPath)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "пуст") {
		t.Errorf("пустой файл промпта должен отклоняться: %v", err)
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
	t.Setenv("LLM_TEMPERATURE", "3")
	t.Setenv("LLM_REWRITE_TEMPERATURE", "-1")
	t.Setenv("LLM_TIMEOUT", "0s")
	t.Setenv("LLM_RETRIES", "99")
	t.Setenv("LLM_PRICE_INPUT", "-0.5")
	t.Setenv("LLM_PRICE_OUTPUT", "дорого")

	_, err := Load()
	if err == nil {
		t.Fatal("ожидалась ошибка валидации")
	}
	for _, want := range []string{
		"TELEGRAM_CHANNEL_ID", "MAX_NEWS", "RUN_INTERVAL", "MAX_AGE", "SOURCE_WEIGHTS",
		"SEARCH_FEEDS", "FETCH_ARTICLES", "LLM_TEMPERATURE", "LLM_REWRITE_TEMPERATURE",
		"LLM_TIMEOUT", "LLM_RETRIES", "LLM_PRICE_INPUT", "LLM_PRICE_OUTPUT",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("в ошибке нет %s: %v", want, err)
		}
	}
}
