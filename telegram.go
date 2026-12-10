package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// telegramLimit — чуть меньше предела Telegram в 4096 знаков UTF-16.
const telegramLimit = 4000

type Telegram struct {
	app   *App
	bot   *bot.Bot
	owner int64  // 0 — ещё не настроен, бот подскажет chat id
	url   string // адрес доски для ссылок, может быть пустым
}

func NewTelegram(app *App, token string, owner int64, url string, opts ...bot.Option) (*Telegram, error) {
	tg := &Telegram{app: app, owner: owner, url: strings.TrimRight(url, "/")}
	opts = append([]bot.Option{
		bot.WithSkipGetMe(), // не падать на старте, если Telegram недоступен
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, u *models.Update) {
			if u.Message != nil {
				tg.onMessage(ctx, u.Message)
			}
		}),
	}, opts...)
	b, err := bot.New(token, opts...)
	if err != nil {
		return nil, err
	}
	tg.bot = b
	return tg, nil
}

func (tg *Telegram) onMessage(ctx context.Context, m *models.Message) {
	switch {
	case tg.owner == 0:
		tg.send(ctx, m.Chat.ID, fmt.Sprintf("Ваш chat id: %d\nЗапишите его в TELEGRAM_CHAT_ID и перезапустите taskvoy.", m.Chat.ID))
	case m.Chat.ID != tg.owner:
		slog.Warn("сообщение от чужого", "chat", m.Chat.ID)
	case m.Text == "":
		tg.send(ctx, tg.owner, "Пока понимаю только текст.")
	case strings.HasPrefix(m.Text, "/"):
		tg.send(ctx, tg.owner, "Напишите задачу обычным текстом, я поставлю её на доску.")
	default:
		t, err := tg.app.CreateFromText(ctx, m.Text, "вы")
		if err != nil {
			slog.Error("задача из Telegram", "err", err)
			tg.send(ctx, tg.owner, "Не получилось сохранить задачу, попробуйте ещё раз.")
			return
		}
		tg.send(ctx, tg.owner, createdText(t))
	}
}

func createdText(t Task) string {
	s := fmt.Sprintf("Задача #%d: %s", t.ID, t.Title)
	if list := t.CriteriaList(); len(list) > 0 {
		s += "\n\nСчитается готовой, если:\n• " + strings.Join(list, "\n• ")
	}
	return s
}

// Notify сообщает владельцу, что задача принята или ждёт его решения.
func (tg *Telegram) Notify(ctx context.Context, t Task) {
	if tg.owner == 0 {
		return
	}
	head := fmt.Sprintf("✅ #%d %s", t.ID, t.Title)
	body := t.Result
	if t.Status == Review {
		head = fmt.Sprintf("👀 #%d %s\nЖдёт вашей проверки.", t.ID, t.Title)
		if t.Review != "" {
			body = t.Review + "\n\n" + body
		}
	}
	tail := ""
	if tg.url != "" {
		tail = fmt.Sprintf("\n\n%s/tasks/%d", tg.url, t.ID)
	}
	body = truncate(body, telegramLimit-utf16Len(head)-utf16Len(tail)-2)
	tg.send(ctx, tg.owner, head+"\n\n"+body+tail)
}

func (tg *Telegram) send(ctx context.Context, chat int64, text string) {
	_, err := tg.bot.SendMessage(ctx, &bot.SendMessageParams{ChatID: chat, Text: truncate(text, telegramLimit)})
	if err != nil {
		slog.Error("не отправил в Telegram", "err", err)
	}
}

// Telegram считает длину в единицах UTF-16: эмодзи занимает две.
func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func truncate(s string, limit int) string {
	if utf16Len(s) <= limit {
		return s
	}
	n := 1 // место под многоточие
	for i, r := range s {
		if n += utf16.RuneLen(r); n > limit {
			return s[:i] + "…"
		}
	}
	return s
}
