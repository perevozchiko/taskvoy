package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer string

func (key bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(key))
	return http.DefaultTransport.RoundTrip(r)
}

func serveApp(t *testing.T, app *App) string {
	t.Helper()
	srv := httptest.NewServer(app.Handler("пароль"))
	t.Cleanup(srv.Close)
	return srv.URL
}

// connect заводит агента и подключает его настоящим MCP-клиентом.
func connect(t *testing.T, app *App, url, name string) *mcp.ClientSession {
	t.Helper()
	key := must[string](t)(app.store.AddAgent(t.Context(), name))
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session := must[*mcp.ClientSession](t)(client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:             url + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer(key)},
		DisableStandaloneSSE: true,
	}, nil))
	t.Cleanup(func() { session.Close() })
	return session
}

func call(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res := must[*mcp.CallToolResult](t)(s.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args}))
	if len(res.Content) == 0 {
		t.Fatalf("%s: пустой ответ", tool)
	}
	return res.Content[0].(*mcp.TextContent).Text, !res.IsError
}

func wantText(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("в ответе нет %q:\n%s", want, got)
	}
}

func TestMCPRequiresKey(t *testing.T) {
	app, _ := newApp(t, nil)
	url := serveApp(t, app)
	for _, header := range []string{"", "Bearer ", "Bearer tv_wrong", "Basic OnBhc3N3b3Jk"} {
		req, _ := http.NewRequestWithContext(t.Context(), "POST", url+"/mcp", strings.NewReader("{}"))
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		res := must[*http.Response](t)(http.DefaultClient.Do(req))
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%q: код %d", header, res.StatusCode)
		}
	}
}

func TestMCPTools(t *testing.T) {
	app, _ := newApp(t, nil)
	s := connect(t, app, serveApp(t, app), "a")
	var names []string
	for _, tool := range must[*mcp.ListToolsResult](t)(s.ListTools(t.Context(), nil)).Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if fmt.Sprint(names) != "[create_task submit_result take_task]" {
		t.Fatal(names)
	}
}

// Главный сценарий: взял → сдал наполовину → вернули → доделал → приняли.
func TestMCPFullCycle(t *testing.T) {
	app, sent := newApp(t, strictAI())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	go func() { app.RunReviewer(ctx); close(stopped) }()
	s := connect(t, app, serveApp(t, app), "claude")

	got, _ := call(t, s, "take_task", nil)
	wantText(t, got, "задач нет")

	task := must[Task](t)(app.store.Create(t.Context(), Task{Title: "Найти ссылку", Description: "на сайт", Criteria: "есть ссылка"}))
	got, _ = call(t, s, "take_task", nil)
	wantText(t, got, "Найти ссылку")
	wantText(t, got, "на сайт")
	wantText(t, got, "- есть ссылка")
	if strings.Contains(got, "Прошлая попытка") {
		t.Error("у новой задачи нет прошлых попыток")
	}

	got, _ = call(t, s, "submit_result", map[string]any{"task_id": task.ID, "result": "готово!"})
	wantText(t, got, "возвращена")
	wantText(t, got, "✗ есть ссылка")

	got, _ = call(t, s, "take_task", nil)
	wantText(t, got, "Прошлая попытка не принята")
	wantText(t, got, "готово!")

	got, _ = call(t, s, "submit_result", map[string]any{"task_id": task.ID, "result": "ссылка: https://example.com"})
	wantText(t, got, "принята")

	done := wantStatus(t, app.store, task.ID, Done)
	if done.Agent != "claude" || done.Attempts != 1 {
		t.Errorf("%+v", done)
	}
	cancel()
	<-stopped
	if len(*sent) != 1 {
		t.Errorf("уведомлений %d", len(*sent))
	}
}

func TestMCPAgentsDelegate(t *testing.T) {
	app, _ := newApp(t, nil)
	url := serveApp(t, app)
	boss, worker := connect(t, app, url, "boss"), connect(t, app, url, "worker")

	got, ok := call(t, boss, "create_task", map[string]any{
		"title": "Часть работы", "description": "подробности", "criteria": []string{"раз", "два"},
	})
	if !ok {
		t.Fatal(got)
	}
	wantText(t, got, "#1")
	got, _ = call(t, worker, "take_task", nil)
	wantText(t, got, "Часть работы")

	task := wantStatus(t, app.store, 1, Doing)
	if task.Author != "boss" || task.Agent != "worker" {
		t.Errorf("поставил %q, делает %q", task.Author, task.Agent)
	}
	if got, ok := call(t, boss, "submit_result", map[string]any{"task_id": 1, "result": "сделал"}); ok {
		t.Errorf("сдал чужую задачу: %s", got)
	}

	got, _ = call(t, worker, "take_task", map[string]any{"skip": []int{1}})
	wantText(t, got, "задач нет")
	wantStatus(t, app.store, 1, Todo)
}

func TestMCPWithoutAIWaitsForHuman(t *testing.T) {
	app, _ := newApp(t, nil)
	s := connect(t, app, serveApp(t, app), "a")
	task := addTask(t, app.store, "задача")
	call(t, s, "take_task", nil)
	got, _ := call(t, s, "submit_result", map[string]any{"task_id": task.ID, "result": "отчёт"})
	wantText(t, got, "ждёт решения человека")
}

func TestMCPRejectsBadInput(t *testing.T) {
	app, _ := newApp(t, nil)
	s := connect(t, app, serveApp(t, app), "a")
	addTask(t, app.store, "задача")
	call(t, s, "take_task", nil)

	for name, tc := range map[string]struct {
		tool string
		args map[string]any
	}{
		"пустой отчёт":     {"submit_result", map[string]any{"task_id": 1, "result": "  "}},
		"огромный отчёт":   {"submit_result", map[string]any{"task_id": 1, "result": strings.Repeat("я", maxResult+1)}},
		"нет такой задачи": {"submit_result", map[string]any{"task_id": 99, "result": "отчёт"}},
		"без названия":     {"create_task", map[string]any{"title": " ", "description": "", "criteria": []string{"раз"}}},
		"без критериев":    {"create_task", map[string]any{"title": "т", "description": "", "criteria": []string{" "}}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := call(t, s, tc.tool, tc.args); ok {
				t.Fatalf("приняли: %s", got)
			}
		})
	}
	wantStatus(t, app.store, 1, Doing)
}
