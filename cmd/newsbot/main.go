// Команда newsbot запускает Telegram-агента, который собирает новости,
// пишет черновики постов и публикует их только после одобрения администратора.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"newsbot/internal/agent"
	"newsbot/internal/config"
	"newsbot/internal/storage"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("newsbot: ")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("проверьте настройки:\n%v", err)
	}

	store, err := storage.Open(cfg.StateFile)
	if err != nil {
		log.Fatalf("хранилище состояния: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	drafts, seen := store.Stats()
	style := cfg.PromptStyle
	if cfg.PromptFile != "" {
		style += " (промпт из " + cfg.PromptFile + ")"
	}
	log.Printf("тема «%s», лент: %d, поисковых: %d, новостей в посте: до %d, генератор: %s, стиль: %s",
		cfg.Topic, len(cfg.Feeds), len(cfg.SearchFeeds), cfg.MaxNews, generatorName(cfg), style)
	if cfg.LLMAPIKey != "" {
		log.Printf("LLM: модель=%s, «Переписать»=%s, температура=%.2f/%.2f, таймаут=%s, повторов=%d, цены за 1M токенов: вход $%.4f, выход $%.4f",
			cfg.LLMModel, cfg.LLMRewriteModel, cfg.LLMTemperature, cfg.LLMRewriteTemperature,
			cfg.LLMTimeout, cfg.LLMRetries, cfg.LLMPriceInput, cfg.LLMPriceOutput)
	}
	log.Printf("состояние: %s (черновиков: %d, ссылок: %d)", cfg.StateFile, drafts, seen)
	if cfg.ChannelID != 0 {
		log.Printf("публикация в канал %d", cfg.ChannelID)
	} else {
		log.Printf("канал не задан — публикация в чат администратора %d", cfg.AdminID)
	}
	if cfg.Interval > 0 {
		log.Printf("автосбор каждые %s", cfg.Interval)
	} else {
		log.Print("автосбор выключен, запуск вручную: /run")
	}

	if err := agent.New(cfg, store).Run(ctx); err != nil {
		log.Fatalf("остановлен с ошибкой: %v", err)
	}
	log.Print("остановлен")
}

func generatorName(cfg config.Config) string {
	if cfg.LLMAPIKey == "" {
		return "шаблон (LLM_API_KEY не задан)"
	}
	return cfg.LLMModel + " @ " + cfg.LLMBaseURL
}
