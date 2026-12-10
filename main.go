// Taskvoy — доска задач, на которой работают AI-агенты.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

const usage = `Использование:
  taskvoy                      запустить сервер
  taskvoy agent add ИМЯ        завести агента и получить его ключ
  taskvoy agent remove ИМЯ     отозвать ключ агента
  taskvoy agent list           показать агентов`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "taskvoy:", err)
		os.Exit(1)
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] != "agent" {
		return errors.New(usage)
	}
	store, err := OpenStore(env("TASKVOY_DB", "taskvoy.db"))
	if err != nil {
		return err
	}
	defer store.Close()
	if len(args) > 0 {
		return agentCommand(ctx, store, args[1:])
	}
	return serve(ctx, store)
}

func agentCommand(ctx context.Context, store *Store, args []string) error {
	switch {
	case len(args) == 2 && args[0] == "add":
		key, err := store.AddAgent(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Printf("Ключ агента %s (показывается один раз):\n%s\n\nПодключить Claude Code:\n"+
			"claude mcp add --transport http taskvoy %s/mcp --header \"Authorization: Bearer %s\"\n",
			args[1], key, env("TASKVOY_URL", "http://localhost:8700"), key)
		return nil
	case len(args) == 2 && args[0] == "remove":
		return store.RemoveAgent(ctx, args[1])
	case len(args) == 1 && args[0] == "list":
		names, err := store.Agents(ctx)
		for _, name := range names {
			fmt.Println(name)
		}
		return err
	}
	return errors.New(usage)
}

// newAI выбирает, через что работать с Claude: подписку, API или ничего.
func newAI() (AI, error) {
	switch mode := os.Getenv("TASKVOY_AI"); mode {
	case "claude-code":
		return NewClaudeCode("claude")
	case "":
	default:
		return nil, fmt.Errorf("TASKVOY_AI: не знаю %q, можно claude-code", mode)
	}
	if env("ANTHROPIC_API_KEY", env("ANTHROPIC_AUTH_TOKEN", os.Getenv("ANTHROPIC_PROFILE"))) != "" {
		return NewClaudeAPI(), nil
	}
	return nil, nil
}

func serve(ctx context.Context, store *Store) error {
	password := os.Getenv("TASKVOY_PASSWORD")
	if password == "" {
		return errors.New("задайте пароль от доски в TASKVOY_PASSWORD")
	}

	ai, err := newAI()
	if err != nil {
		return err
	}
	if ai == nil {
		slog.Warn("Claude не настроен: карточки без обработки, проверяет человек")
	}
	app := NewApp(store, ai)
	if token := os.Getenv("TELEGRAM_BOT_TOKEN"); token != "" {
		owner, err := strconv.ParseInt(env("TELEGRAM_CHAT_ID", "0"), 10, 64)
		if err != nil {
			return fmt.Errorf("TELEGRAM_CHAT_ID должен быть числом: %w", err)
		}
		tg, err := NewTelegram(app, token, owner, os.Getenv("TASKVOY_URL"))
		if err != nil {
			return fmt.Errorf("telegram: %w", err)
		}
		app.notify = tg.Notify
		go tg.bot.Start(ctx)
	} else {
		slog.Warn("нет TELEGRAM_BOT_TOKEN: бот выключен")
	}

	go app.RunReviewer(ctx)

	srv := &http.Server{
		Addr:              env("TASKVOY_ADDR", "127.0.0.1:8700"),
		Handler:           app.Handler(password),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("taskvoy запущен", "addr", srv.Addr)

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
