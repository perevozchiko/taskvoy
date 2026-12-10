package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// NewClaudeAPI спрашивает модель через Claude API, нужен ключ.
func NewClaudeAPI(opts ...option.RequestOption) *Claude {
	client := anthropic.NewClient(opts...)
	return &Claude{ask: func(ctx context.Context, q question) ([]byte, error) {
		resp, err := client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:     model,
			MaxTokens: 16000,
			System:    []anthropic.TextBlockParam{{Text: q.prompt}},
			Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(q.input))},
			OutputConfig: anthropic.OutputConfigParam{
				Effort: anthropic.OutputConfigEffort(q.effort),
				Format: anthropic.JSONOutputFormatParam{Schema: q.schema},
			},
		})
		if err != nil {
			return nil, err
		}
		if resp.StopReason != anthropic.StopReasonEndTurn {
			return nil, fmt.Errorf("%w: %s", errUnusable, resp.StopReason)
		}
		// Ответ может начинаться с блоков размышления, берём только текст.
		var text strings.Builder
		for _, block := range resp.Content {
			if b, ok := block.AsAny().(anthropic.TextBlock); ok {
				text.WriteString(b.Text)
			}
		}
		return []byte(text.String()), nil
	}}
}
