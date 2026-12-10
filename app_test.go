package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeAI struct {
	card    Card
	cardErr error
	review  func(Task) (Verdict, error)
}

func (f *fakeAI) Dispatch(context.Context, string) (Card, error) { return f.card, f.cardErr }
func (f *fakeAI) Review(_ context.Context, t Task) (Verdict, error) {
	return f.review(t)
}

// strictAI принимает работу, только если в отчёте есть слово «ссылка».
func strictAI() *fakeAI {
	return &fakeAI{review: func(t Task) (Verdict, error) {
		return Verdict{[]Check{{"есть ссылка", "проверил", strings.Contains(t.Result, "ссылка")}}}, nil
	}}
}

// newApp собирает приложение, которое складывает уведомления в срез.
func newApp(t *testing.T, ai AI) (*App, *[]Task) {
	t.Helper()
	app := NewApp(newStore(t), ai)
	sent := &[]Task{}
	app.notify = func(_ context.Context, t Task) { *sent = append(*sent, t) }
	return app, sent
}

// submit проводит новую задачу до сдачи отчёта.
func submit(t *testing.T, app *App, result string) Task {
	t.Helper()
	addTask(t, app.store, "задача")
	task := must[Task](t)(app.store.Take(t.Context(), "a", nil))
	return must[Task](t)(app.Submit(t.Context(), "a", task.ID, result))
}

func TestCreateFromText(t *testing.T) {
	app, _ := newApp(t, &fakeAI{card: Card{"Название", "Описание", []string{"раз", "два"}}})
	got := must[Task](t)(app.CreateFromText(t.Context(), "сделай что-нибудь", "вы"))
	if got.Title != "Название" || got.Criteria != "раз\nдва" || got.Author != "вы" || got.Status != Todo {
		t.Fatalf("%+v", got)
	}
}

func TestCreateFromTextWithoutDispatcher(t *testing.T) {
	long := strings.Repeat("я", 100) + "\nподробности"
	broken := &fakeAI{cardErr: errors.New("нет связи")}
	for name, ai := range map[string]AI{"нет ключа": nil, "сбой": broken} {
		app, _ := newApp(t, ai)
		got := must[Task](t)(app.CreateFromText(t.Context(), long, "вы"))
		if got.Description != long || len([]rune(got.Title)) != 80 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestReviewAccepts(t *testing.T) {
	app, sent := newApp(t, strictAI())
	task := submit(t, app, "вот ссылка")
	app.reviewPending(t.Context())

	if got := wantStatus(t, app.store, task.ID, Done); got.Review != "✓ есть ссылка — проверил" {
		t.Errorf("заключение %q", got.Review)
	}
	if len(*sent) != 1 || (*sent)[0].Result != "вот ссылка" {
		t.Errorf("уведомления %+v", *sent)
	}
}

func TestReviewRejectsQuietly(t *testing.T) {
	app, sent := newApp(t, strictAI())
	task := submit(t, app, "готово")
	app.reviewPending(t.Context())
	wantStatus(t, app.store, task.ID, Doing)
	if len(*sent) != 0 {
		t.Errorf("человека потревожили возвратом: %+v", *sent)
	}
}

func TestHumanCalledAfterMaxAttempts(t *testing.T) {
	app, sent := newApp(t, strictAI())
	task := submit(t, app, "готово")
	for range maxAttempts - 1 {
		app.reviewPending(t.Context())
		must[Task](t)(app.Submit(t.Context(), "a", task.ID, "точно готово"))
	}
	app.reviewPending(t.Context())
	app.reviewPending(t.Context()) // лишний проход ничего не меняет

	if got := wantStatus(t, app.store, task.ID, Review); !app.NeedsHuman(got) {
		t.Error("задача не отдана человеку")
	}
	if len(*sent) != 1 {
		t.Errorf("уведомлений %d, нужно одно", len(*sent))
	}
}

func TestUnusableVerdictGoesToHuman(t *testing.T) {
	app, sent := newApp(t, &fakeAI{review: func(Task) (Verdict, error) { return Verdict{}, errUnusable }})
	task := submit(t, app, "отчёт")
	app.reviewPending(t.Context())
	if got := wantStatus(t, app.store, task.ID, Review); !app.NeedsHuman(got) || len(*sent) != 1 {
		t.Fatalf("%+v, уведомлений %d", got, len(*sent))
	}
}

func TestNetworkErrorDoesNotBlockOthers(t *testing.T) {
	down := true
	app, sent := newApp(t, &fakeAI{review: func(t Task) (Verdict, error) {
		if down && t.Result == "первый" {
			return Verdict{}, errors.New("нет связи")
		}
		return Verdict{[]Check{{Met: true}}}, nil
	}})
	first, second := submit(t, app, "первый"), submit(t, app, "второй")

	app.reviewPending(t.Context())
	wantStatus(t, app.store, second.ID, Done)
	if got := wantStatus(t, app.store, first.ID, Review); app.NeedsHuman(got) {
		t.Error("сбой сети — не повод звать человека")
	}

	down = false
	app.reviewPending(t.Context())
	wantStatus(t, app.store, first.ID, Done)
	if len(*sent) != 2 {
		t.Errorf("уведомлений %d", len(*sent))
	}
}

func TestWithoutAIHumanReviews(t *testing.T) {
	app, sent := newApp(t, nil)
	task := submit(t, app, "отчёт")
	if !app.NeedsHuman(task) || len(*sent) != 1 {
		t.Fatalf("%+v, уведомлений %d", task, len(*sent))
	}
}

func TestRunReviewerPicksUpWork(t *testing.T) {
	app, _ := newApp(t, strictAI())
	before := submit(t, app, "ссылка, сдано до запуска")

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { app.RunReviewer(ctx); close(stopped) }()

	if got := must[Task](t)(app.WaitVerdict(ctx, before.ID, 5*time.Second)); got.Status != Done {
		t.Fatalf("сданная до запуска: %s", got.Status)
	}
	after := submit(t, app, "ссылка, сдано после")
	if got := must[Task](t)(app.WaitVerdict(ctx, after.ID, 5*time.Second)); got.Status != Done {
		t.Fatalf("сданная после запуска: %s", got.Status)
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("проверяющий не остановился")
	}
}

func TestWaitVerdictTimesOut(t *testing.T) {
	app, _ := newApp(t, strictAI()) // проверяющий не запущен
	task := submit(t, app, "отчёт")
	if got := must[Task](t)(app.WaitVerdict(t.Context(), task.ID, 10*time.Millisecond)); got.Status != Review {
		t.Fatal(got.Status)
	}
}
