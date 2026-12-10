package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

type statusInfo struct {
	Status Status
	Name   string
}

// statuses — порядок групп на доске и пунктов в форме.
var statuses = []statusInfo{
	{Review, "На проверке"},
	{Doing, "В работе"},
	{Todo, "В очереди"},
	{Done, "Готово"},
}

func statusName(s Status) string {
	for _, info := range statuses {
		if info.Status == s {
			return info.Name
		}
	}
	return ""
}

type group struct {
	statusInfo
	Tasks []Task
}

type taskPage struct {
	Task
	Statuses []statusInfo
	Error    string
}

// Handler собирает весь HTTP: доску для человека и /mcp для агентов.
func (a *App) Handler(password string) http.Handler {
	tmpl := template.Must(template.New("").Funcs(template.FuncMap{
		"ago":        func(t time.Time) string { return ago(time.Since(t)) },
		"statusName": statusName,
		"needsHuman": a.NeedsHuman,
	}).ParseFS(webFS, "web/templates/*.html"))

	render := func(w http.ResponseWriter, code int, name string, data any) {
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		buf.WriteTo(w)
	}

	board := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			tasks, err := a.store.List(r.Context())
			if err != nil {
				fail(w, err)
				return
			}
			render(w, http.StatusOK, name, groupTasks(tasks))
		}
	}

	showTask := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			t, err := a.taskFromPath(r)
			if err != nil {
				fail(w, err)
				return
			}
			render(w, http.StatusOK, name, taskPage{Task: t, Statuses: statuses})
		}
	}

	web := http.NewServeMux()
	web.HandleFunc("GET /{$}", board("index.html"))
	web.HandleFunc("GET /tasks", board("list"))
	web.HandleFunc("GET /tasks/new", func(w http.ResponseWriter, r *http.Request) {
		render(w, http.StatusOK, "task.html", taskPage{})
	})
	web.HandleFunc("GET /tasks/{id}", showTask("task.html"))
	web.HandleFunc("GET /tasks/{id}/report", showTask("report"))

	web.HandleFunc("POST /tasks", func(w http.ResponseWriter, r *http.Request) {
		t := taskFromForm(w, r)
		t.Author = "вы"
		if t.Title == "" {
			render(w, http.StatusUnprocessableEntity, "task.html", taskPage{Task: t, Error: "Нужно название."})
			return
		}
		if _, err := a.store.Create(r.Context(), t); err != nil {
			fail(w, err)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})

	web.HandleFunc("POST /tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		current, err := a.taskFromPath(r)
		if err != nil {
			fail(w, err)
			return
		}
		t, was := taskFromForm(w, r), Status(r.FormValue("was"))
		t.ID, t.Status = current.ID, Status(r.FormValue("status"))
		if statusName(t.Status) == "" || statusName(was) == "" {
			http.Error(w, "неизвестный статус", http.StatusBadRequest)
			return
		}
		if t.Title == "" {
			current.Title, current.Description, current.Criteria = t.Title, t.Description, t.Criteria
			render(w, http.StatusUnprocessableEntity, "task.html",
				taskPage{Task: current, Statuses: statuses, Error: "Нужно название."})
			return
		}
		if _, err := a.store.Edit(r.Context(), t, was); err != nil {
			fail(w, err)
			return
		}
		a.wakeReviewer() // человек мог отправить задачу на повторную проверку
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})

	static, err := fs.Sub(webFS, "web/static")
	if err != nil {
		panic(err)
	}
	web.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	mux := http.NewServeMux()
	mux.Handle("/mcp", a.mcpHandler())
	// Браузер сам прикладывает пароль к запросам, поэтому чужие сайты отсекаем.
	mux.Handle("/", basicAuth(password, http.NewCrossOriginProtection().Handler(secure(web))))
	return mux
}

func (a *App) taskFromPath(r *http.Request) (Task, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return Task{}, ErrNotFound
	}
	return a.store.Get(r.Context(), id)
}

func taskFromForm(w http.ResponseWriter, r *http.Request) Task {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	field := func(name string) string {
		// Браузеры присылают переводы строк как \r\n.
		return strings.TrimSpace(strings.ReplaceAll(r.FormValue(name), "\r\n", "\n"))
	}
	return Task{Title: field("title"), Description: field("description"), Criteria: field("criteria")}
}

func groupTasks(tasks []Task) []group {
	var groups []group
	for _, info := range statuses {
		g := group{statusInfo: info}
		for _, t := range tasks {
			if t.Status == info.Status {
				g.Tasks = append(g.Tasks, t)
			}
		}
		if len(g.Tasks) > 0 {
			groups = append(groups, g)
		}
	}
	return groups
}

func fail(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	slog.Error("запрос", "err", err)
	http.Error(w, "внутренняя ошибка", http.StatusInternalServerError)
}

func basicAuth(password string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pass, _ := r.BasicAuth()
		got := sha256.Sum256([]byte(pass))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="taskvoy", charset="UTF-8"`)
			http.Error(w, "нужен пароль", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "только что"
	case d < time.Hour:
		return fmt.Sprintf("%d мин назад", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d ч назад", int(d.Hours()))
	default:
		return fmt.Sprintf("%d дн назад", int(d.Hours()/24))
	}
}
