package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("newsbot: ")

	cfg, err := LoadConfig()
	if err != nil {
		log.Fatalf("проверьте настройки:\n%v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("тема «%s», лент: %d, новостей в посте: до %d, генератор: %s",
		cfg.Topic, len(cfg.Feeds), cfg.MaxNews, generatorName(cfg))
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

	if err := NewAgent(cfg).Run(ctx); err != nil {
		log.Fatalf("остановлен с ошибкой: %v", err)
	}
	log.Print("остановлен")
}

func generatorName(cfg Config) string {
	if cfg.LLMAPIKey == "" {
		return "шаблон (LLM_API_KEY не задан)"
	}
	return cfg.LLMModel + " @ " + cfg.LLMBaseURL
}
