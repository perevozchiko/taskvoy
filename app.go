package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// App связывает базу, помощников и уведомления.
type App struct {
	store  *Store
	ai     AI                          // nil — без ключа Claude: проверяет человек
	notify func(context.Context, Task) // nil — без Telegram
	wake   chan struct{}
}

func NewApp(store *Store, ai AI) *App {
	return &App{store: store, ai: ai, wake: make(chan struct{}, 1)}
}

// CreateFromText делает карточку из обычного текста. Если диспетчер недоступен,
// сохраняет текст как есть: задача важнее красивой карточки.
func (a *App) CreateFromText(ctx context.Context, text, author string) (Task, error) {
	t := Task{Title: firstLine(text), Description: text, Author: author}
	if a.ai != nil {
		card, err := a.ai.Dispatch(ctx, text)
		if err != nil {
			slog.Error("диспетчер не справился, сохраняю текст как есть", "err", err)
		} else {
			t.Title, t.Description = card.Title, card.Description
			t.Criteria = strings.Join(card.Criteria, "\n")
		}
	}
	return a.store.Create(ctx, t)
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if r := []rune(line); len(r) > 80 {
		return string(r[:79]) + "…"
	}
	return line
}

// Submit принимает отчёт агента и отправляет его на проверку.
func (a *App) Submit(ctx context.Context, agent string, id int64, result string) (Task, error) {
	t, err := a.store.Submit(ctx, agent, id, result)
	if err != nil {
		return Task{}, err
	}
	if a.ai == nil {
		a.send(ctx, t) // проверять некому, зовём человека
	}
	a.wakeReviewer()
	return t, nil
}

// WaitVerdict ждёт заключения, чтобы агент сразу узнал замечания. Не дождался —
// вернёт задачу в текущем виде.
func (a *App) WaitVerdict(ctx context.Context, id int64, timeout time.Duration) (Task, error) {
	deadline := time.Now().Add(timeout)
	for {
		t, err := a.store.Get(ctx, id)
		if err != nil || t.Status != Review || a.NeedsHuman(t) || time.Now().After(deadline) {
			return t, err
		}
		select {
		case <-ctx.Done():
			return t, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// NeedsHuman: задача сдана, но принять её может только человек.
func (a *App) NeedsHuman(t Task) bool {
	return t.Status == Review && (a.ai == nil || t.Attempts >= maxAttempts || t.Result == "")
}

func (a *App) wakeReviewer() {
	select {
	case a.wake <- struct{}{}:
	default: // уже разбужен
	}
}

func (a *App) send(ctx context.Context, t Task) {
	if a.notify != nil {
		a.notify(ctx, t)
	}
}

// RunReviewer проверяет сданные задачи, пока жив ctx. Очередь лежит в базе,
// поэтому после перезапуска проверка продолжится с того же места.
func (a *App) RunReviewer(ctx context.Context) {
	if a.ai == nil {
		return
	}
	for {
		a.reviewPending(ctx)
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		case <-time.After(time.Minute): // повтор после сбоев сети
		}
	}
}

func (a *App) reviewPending(ctx context.Context) {
	tasks, err := a.store.PendingReviews(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("очередь проверки", "err", err)
		}
		return
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			return
		}
		a.reviewOne(ctx, t)
	}
}

func (a *App) reviewOne(ctx context.Context, t Task) {
	v, err := a.ai.Review(ctx, t)
	var after Task
	switch {
	case errors.Is(err, errUnusable):
		after, err = a.store.Escalate(ctx, t, "Проверяющий не смог дать заключение, решите сами.")
	case err != nil:
		slog.Error("проверка не удалась, повторю", "task", t.ID, "err", err)
		return
	case v.Accepted():
		after, err = a.store.Accept(ctx, t, v.String())
	default:
		after, err = a.store.Reject(ctx, t, v.String())
	}
	if errors.Is(err, ErrNotFound) {
		return // задачу успели изменить, заключение устарело
	}
	if err != nil {
		slog.Error("не сохранил заключение", "task", t.ID, "err", err)
		return
	}
	slog.Info("проверено", "task", after.ID, "status", after.Status, "attempts", after.Attempts)
	if after.Status == Done || a.NeedsHuman(after) {
		a.send(ctx, after)
	}
}
