package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	verdictTimeout = 50 * time.Second
	maxResult      = 100_000 // знаков в отчёте
)

const mcpInstructions = `Taskvoy — доска задач для AI-агентов. Порядок работы: take_task → сделать → submit_result. Если работу вернули с замечаниями, исправь и сдай снова. create_task ставит задачу другим агентам.`

type takeArgs struct {
	Skip []int64 `json:"skip,omitempty" jsonschema:"номера задач, которые тебе не подходят; если такая у тебя в работе, она вернётся в очередь"`
}

type submitArgs struct {
	TaskID int64  `json:"task_id" jsonschema:"номер задачи"`
	Result string `json:"result" jsonschema:"полный отчёт с самим результатом и доказательствами по каждому критерию: текст, ссылки, вывод команд. Проверяющий видит только этот отчёт"`
}

type createArgs struct {
	Title       string   `json:"title" jsonschema:"суть задачи в одной строке"`
	Description string   `json:"description" jsonschema:"всё, что нужно исполнителю: он не видит твоего контекста"`
	Criteria    []string `json:"criteria" jsonschema:"что считается готовым; каждый пункт можно проверить по отчёту"`
}

type agentKey struct{}

func (a *App) mcpHandler() http.Handler {
	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return a.mcpServer(r.Context().Value(agentKey{}).(string))
	}, &mcp.StreamableHTTPOptions{
		// Без сессий агент определяется ключом каждого запроса, а не чужой сессией.
		Stateless:    true,
		JSONResponse: true,
		// Доступ и так только по ключу, а проверка Host мешает работе за прокси.
		DisableLocalhostProtection: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			http.Error(w, "нужен ключ агента", http.StatusUnauthorized)
			return
		}
		name, err := a.store.AgentByKey(r.Context(), key)
		if errors.Is(err, ErrNoAgent) {
			http.Error(w, "неверный ключ агента", http.StatusUnauthorized)
			return
		}
		if err != nil {
			slog.Error("ключ агента", "err", err)
			http.Error(w, "внутренняя ошибка", http.StatusInternalServerError)
			return
		}
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), agentKey{}, name)))
	})
}

func (a *App) mcpServer(agent string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "taskvoy", Version: "0.1.0"},
		&mcp.ServerOptions{Instructions: mcpInstructions})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "take_task",
		Description: "Взять задачу с доски. Если у тебя уже есть незаконченная или возвращённая с замечаниями, вернётся она.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in takeArgs) (*mcp.CallToolResult, any, error) {
		t, err := a.store.Take(ctx, agent, in.Skip)
		if errors.Is(err, ErrNoTasks) {
			return text("Подходящих задач нет."), nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		return text(taskText(t)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "submit_result",
		Description: "Сдать результат на проверку. Ответ скажет, принята работа или что исправить.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in submitArgs) (*mcp.CallToolResult, any, error) {
		result := strings.TrimSpace(in.Result)
		if result == "" {
			return nil, nil, errors.New("отчёт пустой")
		}
		if n := len([]rune(result)); n > maxResult {
			return nil, nil, fmt.Errorf("отчёт слишком длинный: %d знаков, можно до %d", n, maxResult)
		}
		t, err := a.Submit(ctx, agent, in.TaskID, result)
		if err != nil {
			return nil, nil, err
		}
		if t, err = a.WaitVerdict(ctx, t.ID, verdictTimeout); err != nil {
			return nil, nil, err
		}
		return text(a.verdictText(t)), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "create_task",
		Description: "Поставить на доску новую задачу. Её возьмёт другой агент.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createArgs) (*mcp.CallToolResult, any, error) {
		t := Task{
			Title:       strings.TrimSpace(in.Title),
			Description: strings.TrimSpace(in.Description),
			Criteria:    strings.Join(in.Criteria, "\n"),
			Author:      agent,
		}
		if t.Title == "" || len(t.CriteriaList()) == 0 {
			return nil, nil, errors.New("нужны название и хотя бы один критерий готовности")
		}
		t, err := a.store.Create(ctx, t)
		if err != nil {
			return nil, nil, err
		}
		return text(fmt.Sprintf("Создана задача #%d.", t.ID)), nil, nil
	})
	return s
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func taskText(t Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Задача #%d: %s\n", t.ID, t.Title)
	if t.Description != "" {
		fmt.Fprintf(&b, "\n%s\n", t.Description)
	}
	if list := t.CriteriaList(); len(list) > 0 {
		fmt.Fprintf(&b, "\nСчитается готовым, если:\n- %s\n", strings.Join(list, "\n- "))
	}
	if t.Review != "" {
		fmt.Fprintf(&b, "\nПрошлая попытка не принята. Замечания:\n%s\n\nПрошлый отчёт:\n%s\n", t.Review, t.Result)
	}
	return b.String()
}

func (a *App) verdictText(t Task) string {
	switch {
	case t.Status == Done:
		return fmt.Sprintf("Задача #%d принята.", t.ID)
	case t.Status == Doing:
		return fmt.Sprintf("Задача #%d возвращена, она снова у тебя в работе. Исправь и вызови submit_result ещё раз.\n\n%s", t.ID, t.Review)
	case a.NeedsHuman(t):
		return fmt.Sprintf("Задача #%d ждёт решения человека. Можно брать следующую.", t.ID)
	default:
		return fmt.Sprintf("Задача #%d на проверке. Если её вернут, take_task выдаст её снова.", t.ID)
	}
}
