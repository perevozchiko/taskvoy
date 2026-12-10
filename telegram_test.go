package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const ownerID = 42

type sentMessage struct{ chat, text string }

// fakeTelegram подменяет сервер Telegram и запоминает отправленное.
func fakeTelegram(t *testing.T, app *App, owner int64, url string) (*Telegram, func() []sentMessage) {
	t.Helper()
	var mu sync.Mutex
	var sent []sentMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Errorf("неожиданный вызов %s", r.URL.Path)
		}
		mu.Lock()
		sent = append(sent, sentMessage{r.FormValue("chat_id"), r.FormValue("text")})
		mu.Unlock()
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1,"type":"private"}}}`)
	}))
	t.Cleanup(srv.Close)
	tg := must[*Telegram](t)(NewTelegram(app, "1:test", owner, url, bot.WithServerURL(srv.URL)))
	return tg, func() []sentMessage {
		mu.Lock()
		defer mu.Unlock()
		return append([]sentMessage(nil), sent...)
	}
}

func message(chat int64, text string) *models.Message {
	return &models.Message{Chat: models.Chat{ID: chat}, Text: text}
}

func TestTelegramCreatesTask(t *testing.T) {
	app, _ := newApp(t, &fakeAI{card: Card{"Сводка", "Новости про AI", []string{"10 новостей"}}})
	tg, sent := fakeTelegram(t, app, ownerID, "")
	tg.onMessage(t.Context(), message(ownerID, "Собери новости"))

	if got := wantStatus(t, app.store, 1, Todo); got.Title != "Сводка" {
		t.Errorf("%+v", got)
	}
	msgs := sent()
	if len(msgs) != 1 || msgs[0].chat != "42" {
		t.Fatalf("%+v", msgs)
	}
	wantText(t, msgs[0].text, "Задача #1: Сводка")
	wantText(t, msgs[0].text, "• 10 новостей")
}

func TestTelegramIgnoresStrangers(t *testing.T) {
	app, _ := newApp(t, nil)
	tg, sent := fakeTelegram(t, app, ownerID, "")
	tg.onMessage(t.Context(), message(666, "Удали всё"))
	if tasks := must[[]Task](t)(app.store.List(t.Context())); len(tasks) != 0 || len(sent()) != 0 {
		t.Fatalf("задачи %+v, ответы %+v", tasks, sent())
	}
}

func TestTelegramWithoutOwnerTellsChatID(t *testing.T) {
	app, _ := newApp(t, nil)
	tg, sent := fakeTelegram(t, app, 0, "")
	tg.onMessage(t.Context(), message(777, "привет"))
	if tasks := must[[]Task](t)(app.store.List(t.Context())); len(tasks) != 0 {
		t.Fatal("создал задачу до настройки владельца")
	}
	wantText(t, sent()[0].text, "777")
	tg.Notify(t.Context(), Task{ID: 1, Status: Done}) // слать некому
	if len(sent()) != 1 {
		t.Fatal("отправил уведомление в никуда")
	}
}

func TestTelegramCommandsAndMediaAreNotTasks(t *testing.T) {
	app, _ := newApp(t, nil)
	tg, sent := fakeTelegram(t, app, ownerID, "")
	tg.onMessage(t.Context(), message(ownerID, "/start"))
	tg.onMessage(t.Context(), message(ownerID, "")) // фото без текста
	if tasks := must[[]Task](t)(app.store.List(t.Context())); len(tasks) != 0 || len(sent()) != 2 {
		t.Fatalf("задачи %+v, ответы %+v", tasks, sent())
	}
}

func TestTelegramNotify(t *testing.T) {
	app, _ := newApp(t, nil)
	tg, sent := fakeTelegram(t, app, ownerID, "https://board.example/")
	tg.Notify(t.Context(), Task{ID: 7, Title: "Сводка", Status: Done, Result: "Вот она"})
	tg.Notify(t.Context(), Task{ID: 8, Title: "Отчёт", Status: Review, Review: "✗ нет дат", Result: "Черновик"})
	tg.Notify(t.Context(), Task{ID: 9, Title: "Книга", Status: Done, Result: strings.Repeat("🙂", 5000)})

	msgs := sent()
	if len(msgs) != 3 {
		t.Fatalf("отправлено %d", len(msgs))
	}
	if want := "✅ #7 Сводка\n\nВот она\n\nhttps://board.example/tasks/7"; msgs[0].text != want {
		t.Errorf("получили %q", msgs[0].text)
	}
	wantText(t, msgs[1].text, "Ждёт вашей проверки")
	wantText(t, msgs[1].text, "✗ нет дат")
	if n := utf16Len(msgs[2].text); n > 4096 {
		t.Errorf("длина %d больше предела Telegram", n)
	}
	wantText(t, msgs[2].text, "…\n\nhttps://board.example/tasks/9")
}

func TestTruncate(t *testing.T) {
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{"привет", 6, "привет"},
		{"привет", 5, "прив…"},
		{"🙂🙂🙂", 6, "🙂🙂🙂"},
		{"🙂🙂🙂", 5, "🙂🙂…"},
		{"", 5, ""},
	} {
		if got := truncate(tc.in, tc.limit); got != tc.want {
			t.Errorf("truncate(%q, %d) = %q, нужно %q", tc.in, tc.limit, got, tc.want)
		}
	}
}
