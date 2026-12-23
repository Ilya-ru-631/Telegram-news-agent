// Package config читает и валидирует настройки агента из переменных окружения.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config — настройки агента.
type Config struct {
	BotToken      string             // токен бота от @BotFather
	AdminID       int64              // чат администратора, которому приходят черновики
	ChannelID     int64              // канал для публикации; 0 — публиковать в чат администратора
	Topic         string             // тема по умолчанию
	Feeds         []string           // RSS/Atom-ленты
	SearchFeeds   []string           // шаблоны поисковых RSS с {query}
	MaxNews       int                // сколько новостей брать в один пост
	MaxAge        time.Duration      // максимальный возраст новости; 0 — без ограничения
	SourceWeights map[string]float64 // веса источников: домен или часть названия ленты
	FetchArticles bool               // извлекать полный текст статей по ссылкам
	LLMBaseURL    string             // база OpenAI-совместимого API
	LLMAPIKey     string             // ключ LLM; пусто — генерация по шаблону
	LLMModel      string             // модель
	PromptStyle   string             // встроенный стиль канала
	PromptFile    string             // файл с системным промптом; пусто — промпт стиля
	Prompt        string             // итоговый системный промпт для LLM
	Interval      time.Duration      // период автосбора; 0 — только вручную
	StateFile     string             // путь к JSON-файлу состояния
}

const (
	defaultFeeds       = "https://habr.com/ru/rss/news/?fl=ru,https://3dnews.ru/news/rss/"
	defaultSearchFeeds = "https://news.google.com/rss/search?q={query}&hl=ru&gl=RU&ceid=RU:ru"
	defaultState       = "data/state.json"
	defaultMaxAge      = 72 * time.Hour
)

// Load читает окружение и возвращает все ошибки валидации разом,
// чтобы не запускать бота с половиной настроек.
func Load() (Config, error) {
	cfg := Config{
		BotToken:      strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		Topic:         envOr("TOPIC", "технологии"),
		Feeds:         splitList(envOr("RSS_FEEDS", defaultFeeds)),
		MaxNews:       5,
		MaxAge:        defaultMaxAge,
		FetchArticles: true,
		LLMBaseURL:    strings.TrimRight(envOr("LLM_BASE_URL", "https://api.openai.com/v1"), "/"),
		LLMAPIKey:     strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		LLMModel:      envOr("LLM_MODEL", "gpt-4o-mini"),
		StateFile:     envOr("STATE_FILE", defaultState),
	}

	var errs []error
	if cfg.BotToken == "" {
		errs = append(errs, errors.New("TELEGRAM_BOT_TOKEN не задан"))
	}

	promptFile := strings.TrimSpace(os.Getenv("PROMPT_FILE"))
	if style, prompt, err := resolvePrompt(os.Getenv("PROMPT_STYLE"), promptFile); err != nil {
		errs = append(errs, err)
	} else {
		cfg.PromptStyle = style
		cfg.Prompt = prompt
		cfg.PromptFile = promptFile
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

	if raw := strings.TrimSpace(os.Getenv("MAX_AGE")); raw != "" {
		if d, err := time.ParseDuration(raw); err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("MAX_AGE=%q: нужна длительность вида 72h или 30m (0 — без ограничения)", raw))
		} else {
			cfg.MaxAge = d
		}
	}

	if raw := strings.TrimSpace(os.Getenv("SOURCE_WEIGHTS")); raw != "" {
		weights, err := parseWeights(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("SOURCE_WEIGHTS=%q: %w", raw, err))
		} else {
			cfg.SourceWeights = weights
		}
	}

	searchFeeds, err := parseSearchFeeds(envOr("SEARCH_FEEDS", defaultSearchFeeds))
	if err != nil {
		errs = append(errs, fmt.Errorf("SEARCH_FEEDS: %w", err))
	} else {
		cfg.SearchFeeds = searchFeeds
	}

	if raw := strings.TrimSpace(os.Getenv("FETCH_ARTICLES")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("FETCH_ARTICLES=%q: нужно true или false", raw))
		} else {
			cfg.FetchArticles = b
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

// parseWeights разбирает список вида «habr.com=1.5, 3dnews.ru=1.2».
// Ключи приводятся к нижнему регистру, веса должны быть положительными.
func parseWeights(raw string) (map[string]float64, error) {
	out := make(map[string]float64)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, val, ok := strings.Cut(part, "=")
		if !ok {
			return nil, errors.New("нужен формат источник=вес, например habr.com=1.5")
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" {
			return nil, errors.New("пустое имя источника")
		}
		w, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil || math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 {
			return nil, fmt.Errorf("вес источника %q должен быть положительным числом", key)
		}
		out[key] = w
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseSearchFeeds разбирает шаблоны поисковых лент. Значения off, none и «-»
// отключают поиск по теме; остальные шаблоны обязаны содержать {query}.
func parseSearchFeeds(raw string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "none", "-":
		return nil, nil
	}
	feeds := splitList(raw)
	for _, feed := range feeds {
		if !strings.Contains(feed, "{query}") {
			return nil, fmt.Errorf("шаблон %q должен содержать {query}", feed)
		}
	}
	return feeds, nil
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
