package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// DefaultMaxResult is the budget of a tool result or a resource read, in characters.
const DefaultMaxResult = 16000

// budget cuts s after the last whole line that fits, so that s and a note fit in max
// characters. hint tells the agent how to narrow the request.
func budget(s string, max int, hint string) string {
	total := utf8.RuneCountInString(s)
	if total <= max {
		return s
	}
	note := func(cut int) string {
		return fmt.Sprintf("… %d of %d characters not shown (result limit %d).%s", cut, total, max, hint)
	}
	room := max - utf8.RuneCountInString(note(total))
	n, end := 0, 0
	for {
		i := strings.IndexByte(s[end:], '\n')
		if i < 0 {
			break
		}
		r := utf8.RuneCountInString(s[end : end+i+1])
		if n+r > room {
			break
		}
		n, end = n+r, end+i+1
	}
	return s[:end] + note(total-n)
}

// cutHint says how to narrow a request whose result is text.
func cutHint(tool, uri, text string) string {
	switch {
	case tool == "list_crashes":
		return " Pass a smaller limit, or a namespace."
	case tool == "list_live":
		return " Pass a smaller limit."
	case uri == listURI:
		return " Call list_crashes with a limit or a namespace."
	case strings.Contains(text, "[ids: "):
		return " For one stack, call get_thread with an ID from [ids: ...]."
	}
	return ""
}

// keepBudget cuts the text of each tool result and resource read to h.maxResult.
func (h *handlers) keepBudget(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil {
			return res, err
		}
		switch r := res.(type) {
		case *mcp.CallToolResult:
			tool := req.(*mcp.CallToolRequest).Params.Name
			for _, c := range r.Content {
				if t, ok := c.(*mcp.TextContent); ok {
					t.Text = budget(t.Text, h.maxResult, cutHint(tool, "", t.Text))
				}
			}
		case *mcp.ReadResourceResult:
			for _, c := range r.Contents {
				c.Text = budget(c.Text, h.maxResult, cutHint("", c.URI, c.Text))
			}
		}
		return res, err
	}
}
