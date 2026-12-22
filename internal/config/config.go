// Package config читает и валидирует настройки агента из переменных окружения.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config — настройки агента.
type Config struct {
	BotToken   string        // токен бота от @BotFather
	AdminID    int64         // чат администратора, которому приходят черновики
	ChannelID  int64         // канал для публикации; 0 — публиковать в чат администратора
	Topic      string        // тема по умолчанию
	Feeds      []string      // RSS/Atom-ленты
	MaxNews    int           // сколько новостей брать в один пост
	LLMBaseURL string        // база OpenAI-совместимого API
	LLMAPIKey  string        // ключ LLM; пусто — генерация по шаблону
	LLMModel   string        // модель
	Interval   time.Duration // период автосбора; 0 — только вручную
	StateFile  string        // путь к JSON-файлу состояния
}

const (
	defaultFeeds = "https://habr.com/ru/rss/news/?fl=ru,https://3dnews.ru/news/rss/"
	defaultState = "data/state.json"
)

// Load читает окружение и возвращает все ошибки валидации разом,
// чтобы не запускать бота с половиной настроек.
func Load() (Config, error) {
	cfg := Config{
		BotToken:   strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		Topic:      envOr("TOPIC", "технологии"),
		Feeds:      splitList(envOr("RSS_FEEDS", defaultFeeds)),
		MaxNews:    5,
		LLMBaseURL: strings.TrimRight(envOr("LLM_BASE_URL", "https://api.openai.com/v1"), "/"),
		LLMAPIKey:  strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		LLMModel:   envOr("LLM_MODEL", "gpt-4o-mini"),
		StateFile:  envOr("STATE_FILE", defaultState),
	}

	var errs []error
	if cfg.BotToken == "" {
		errs = append(errs, errors.New("TELEGRAM_BOT_TOKEN не задан"))
	}

	if raw := strings.TrimSpace(os.Getenv("ADMIN_CHAT_ID")); raw == "" {
		errs = append(errs, errors.New("ADMIN_CHAT_ID не задан"))
	} else if id, err := strconv.ParseInt(raw, 10, 64); err != nil {
		errs = append(errs, fmt.Errorf("ADMIN_CHAT_ID=%q не похож на числовой id: %w", raw, err))
	} else {
		cfg.AdminID = id
	}

	if raw := strings.TrimSpace(os.Getenv("TELEGRAM_CHANNEL_ID")); raw != "" {
		if id, err := strconv.ParseInt(raw, 10, 64); err != nil {
			errs = append(errs, fmt.Errorf("TELEGRAM_CHANNEL_ID=%q не похож на числовой id: %w", raw, err))
		} else {
			cfg.ChannelID = id
		}
	}

	if raw := strings.TrimSpace(os.Getenv("MAX_NEWS")); raw != "" {
		if n, err := strconv.Atoi(raw); err != nil || n < 1 || n > 10 {
			errs = append(errs, fmt.Errorf("MAX_NEWS=%q: нужно целое число от 1 до 10", raw))
		} else {
			cfg.MaxNews = n
		}
	}

	if raw := strings.TrimSpace(os.Getenv("RUN_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("RUN_INTERVAL=%q: нужен интервал вида 30m или 6h", raw))
		} else {
			cfg.Interval = d
		}
	}

	if len(cfg.Feeds) == 0 {
		errs = append(errs, errors.New("RSS_FEEDS пуст: укажите хотя бы одну ленту"))
	}

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
