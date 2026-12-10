package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type browser struct {
	t *testing.T
	h http.Handler
}

func newBrowser(t *testing.T, ai AI) (browser, *App) {
	app, _ := newApp(t, ai)
	return browser{t, app.Handler("пароль")}, app
}

func (b browser) do(method, path string, form url.Values, change ...func(*http.Request)) (int, string) {
	b.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	req.SetBasicAuth("", "пароль")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, f := range change {
		f(req)
	}
	rec := httptest.NewRecorder()
	b.h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (b browser) want(code int, method, path string, form url.Values, change ...func(*http.Request)) string {
	b.t.Helper()
	got, body := b.do(method, path, form, change...)
	if got != code {
		b.t.Fatalf("%s %s: код %d, нужен %d\n%s", method, path, got, code, body)
	}
	return body
}

func TestWebRequiresPassword(t *testing.T) {
	b, _ := newBrowser(t, nil)
	for _, path := range []string{"/", "/tasks", "/tasks/1", "/static/style.css"} {
		b.want(401, "GET", path, nil, func(r *http.Request) { r.Header.Del("Authorization") })
		b.want(401, "GET", path, nil, func(r *http.Request) { r.SetBasicAuth("", "не тот") })
	}
	b.want(401, "POST", "/tasks", url.Values{"title": {"т"}}, func(r *http.Request) { r.Header.Del("Authorization") })
}

func TestWebBlocksOtherSites(t *testing.T) {
	b, app := newBrowser(t, nil)
	b.want(403, "POST", "/tasks", url.Values{"title": {"подсунутая"}}, func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	})
	if tasks := must[[]Task](t)(app.store.List(t.Context())); len(tasks) != 0 {
		t.Fatal("чужой сайт создал задачу")
	}
}

func TestWebCreateAndEdit(t *testing.T) {
	b, app := newBrowser(t, nil)
	wantText(t, b.want(200, "GET", "/", nil), "Задач пока нет")
	wantText(t, b.want(200, "GET", "/tasks/new", nil), "Создать")

	b.want(303, "POST", "/tasks", url.Values{
		"title": {" Сводка "}, "description": {"Про AI"}, "criteria": {"раз\r\nдва"},
	})
	task := wantStatus(t, app.store, 1, Todo)
	if task.Title != "Сводка" || task.Criteria != "раз\nдва" {
		t.Fatalf("%+v", task)
	}
	board := b.want(200, "GET", "/", nil)
	wantText(t, board, "Сводка")
	wantText(t, board, "В очереди")
	wantText(t, b.want(200, "GET", "/tasks/1", nil), `value="Сводка"`)

	b.want(303, "POST", "/tasks/1", url.Values{"title": {"Обзор"}, "status": {"done"}, "was": {"todo"}})
	if got := wantStatus(t, app.store, 1, Done); got.Title != "Обзор" {
		t.Fatalf("%+v", got)
	}
}

func TestWebKeepsInputOnError(t *testing.T) {
	b, app := newBrowser(t, nil)
	body := b.want(422, "POST", "/tasks", url.Values{"title": {" "}, "description": {"длинный текст"}})
	wantText(t, body, "Нужно название")
	wantText(t, body, "длинный текст")

	addTask(t, app.store, "задача")
	body = b.want(422, "POST", "/tasks/1", url.Values{"title": {""}, "description": {"правка"}, "status": {"todo"}, "was": {"todo"}})
	wantText(t, body, "правка")
	wantText(t, body, `action="/tasks/1"`)
}

func TestWebEditDoesNotUndoAgent(t *testing.T) {
	b, app := newBrowser(t, nil)
	addTask(t, app.store, "задача")
	must[Task](t)(app.store.Take(t.Context(), "a", nil)) // форма открыта, статус в ней — todo
	b.want(303, "POST", "/tasks/1", url.Values{"title": {"новое"}, "status": {"todo"}, "was": {"todo"}})
	wantStatus(t, app.store, 1, Doing)
}

func TestWebErrors(t *testing.T) {
	b, app := newBrowser(t, nil)
	addTask(t, app.store, "задача")
	b.want(404, "GET", "/tasks/99", nil)
	b.want(404, "GET", "/tasks/abc", nil)
	b.want(404, "GET", "/nope", nil)
	b.want(404, "POST", "/tasks/99", url.Values{"title": {"т"}, "status": {"todo"}, "was": {"todo"}})
	b.want(400, "POST", "/tasks/1", url.Values{"title": {"т"}, "status": {"deleted"}, "was": {"todo"}})
}

func TestWebEscapesAgentText(t *testing.T) {
	b, app := newBrowser(t, nil)
	evil := `<script>alert(1)</script>`
	must[Task](t)(app.store.Create(t.Context(), Task{Title: evil, Description: evil, Criteria: evil, Author: evil}))
	must[Task](t)(app.store.Take(t.Context(), evil, nil))
	must[Task](t)(app.store.Submit(t.Context(), evil, 1, evil))
	for _, path := range []string{"/", "/tasks", "/tasks/1", "/tasks/1/report"} {
		if strings.Contains(b.want(200, "GET", path, nil), evil) {
			t.Errorf("%s: текст агента попал на страницу как HTML", path)
		}
	}
}

func TestWebShowsReport(t *testing.T) {
	b, app := newBrowser(t, strictAI())
	submit(t, app, "вот ссылка на отчёт")
	app.reviewPending(t.Context())
	body := b.want(200, "GET", "/tasks/1", nil)
	wantText(t, body, "вот ссылка на отчёт")
	wantText(t, body, "✓ есть ссылка")

	// Кусок для автообновления — без формы, чтобы не затирать набранное.
	part := b.want(200, "GET", "/tasks/1/report", nil)
	wantText(t, part, "Готово")
	if strings.Contains(part, "<form") {
		t.Error("обновление затрёт форму")
	}
	if strings.Contains(b.want(200, "GET", "/tasks", nil), "<html") {
		t.Error("список обновляется целой страницей")
	}
}

func TestWebMarksTasksForHuman(t *testing.T) {
	b, app := newBrowser(t, nil)
	submit(t, app, "отчёт")
	wantText(t, b.want(200, "GET", "/", nil), "ждёт вас")
}

func TestWebStaticAndHeaders(t *testing.T) {
	b, app := newBrowser(t, nil)
	for _, name := range []string{"style.css", "htmx.min.js", "icon.svg"} {
		b.want(200, "GET", "/static/"+name, nil)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.SetBasicAuth("", "пароль")
	rec := httptest.NewRecorder()
	app.Handler("пароль").ServeHTTP(rec, req)
	wantText(t, rec.Header().Get("Content-Security-Policy"), "default-src 'self'")
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second:     "только что",
		59 * time.Second: "только что",
		5 * time.Minute:  "5 мин назад",
		3 * time.Hour:    "3 ч назад",
		49 * time.Hour:   "2 дн назад",
	} {
		if got := ago(d); got != want {
			t.Errorf("ago(%v) = %q", d, got)
		}
	}
}
