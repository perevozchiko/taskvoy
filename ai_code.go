package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Что Claude Code получает из окружения. Паролей и токенов taskvoy тут нет,
// а ключа API нет нарочно: с ним запросы шли бы мимо подписки.
var claudeCodeEnv = []string{
	"HOME", "PATH", "USER", "TMPDIR", "LANG", "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "SSL_CERT_FILE",
}

// NewClaudeCode спрашивает модель через установленный Claude Code: он работает
// по подписке владельца, ключ API не нужен.
func NewClaudeCode(command string) (*Claude, error) {
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("не нашёл Claude Code: %w", err)
	}
	return &Claude{ask: func(ctx context.Context, q question) ([]byte, error) {
		// Пустая папка: вместе с --restricted это всё, что Claude Code может прочитать.
		dir, err := os.MkdirTemp("", "taskvoy-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		schema, err := json.Marshal(q.schema)
		if err != nil {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, path, "--print",
			"--model", model, "--effort", q.effort, "--system-prompt", q.prompt,
			"--output-format", "json", "--json-schema", string(schema),
			// Только ответ на вопрос: без инструментов, файлов и настроек владельца.
			"--tools", "", "--restricted", "--safe-mode", "--strict-mcp-config",
			"--disable-slash-commands", "--no-session-persistence")
		// Запись @путь в тексте Claude Code заменяет содержимым файла. Отчёт пишет
		// чужой агент, и так он прочитал бы файлы сервера, поэтому @ прячем.
		// Вход — JSON, так что для модели это тот же символ.
		cmd.Stdin = strings.NewReader(strings.ReplaceAll(q.input, "@", `\u0040`))
		cmd.Dir = dir
		cmd.Env = []string{} // пустой список, а не nil: иначе унаследуется всё
		for _, name := range claudeCodeEnv {
			if v, ok := os.LookupEnv(name); ok {
				cmd.Env = append(cmd.Env, name+"="+v)
			}
		}
		cmd.WaitDelay = 5 * time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()

		var out struct {
			IsError bool            `json:"is_error"`
			Subtype string          `json:"subtype"`
			Result  string          `json:"result"`
			Answer  json.RawMessage `json:"structured_output"`
		}
		switch err := json.Unmarshal(stdout.Bytes(), &out); {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil: // не запустился, нет входа и т. п.
			return nil, fmt.Errorf("claude code: %v: %s", runErr, strings.TrimSpace(stderr.String()))
		case out.Subtype == "error_max_structured_output_retries":
			return nil, fmt.Errorf("%w: %s", errUnusable, out.Subtype)
		case out.IsError || runErr != nil: // лимит подписки, сеть, истёкший вход
			return nil, fmt.Errorf("claude code: %s %s", out.Subtype, out.Result)
		case len(out.Answer) == 0:
			return nil, fmt.Errorf("%w: нет ответа по схеме", errUnusable)
		}
		return out.Answer, nil
	}}, nil
}
