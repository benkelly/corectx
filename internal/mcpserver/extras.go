package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Prompts and resources. Claude Code shows each prompt as a slash command,
// /mcp__corectx__<name>, and each resource as an @ mention.

const (
	listURI    = "corectx://crashes"
	cardPrefix = "corectx://crash/"
	cardSuffix = "/card"
)

func (h *handlers) addPrompts(s *mcp.Server) {
	s.AddPrompt(&mcp.Prompt{Name: "explain_crash", Title: "Explain a crash",
		Description: "Find the root cause of one crash. Without an ID, use the newest crash.",
		Arguments:   []*mcp.PromptArgument{{Name: "id", Description: "crash ID from list_crashes, default the newest crash"}},
	}, explainPrompt)
	s.AddPrompt(&mcp.Prompt{Name: "triage_crashes", Title: "Triage recent crashes",
		Description: "Group the recent crashes by crash site and say which to fix first.",
		Arguments:   []*mcp.PromptArgument{{Name: "namespace", Description: "only crashes from this Kubernetes namespace"}},
	}, triagePrompt)
}

func prompt(description, body string) *mcp.GetPromptResult {
	return &mcp.GetPromptResult{Description: description,
		Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: body}}}}
}

func explainPrompt(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	first := "Call list_crashes and take the newest crash."
	if id := req.Params.Arguments["id"]; id != "" {
		if err := checkID(id); err != nil {
			return nil, err
		}
		first = "The crash ID is " + id + "."
	}
	return prompt("Explain a crash", "Use the corectx MCP tools. "+first+` Then:
1. Call get_card and read the crash site and the thread groups.
2. Call get_thread on the crashing thread, and on each thread that the card links to the crash.
3. Call get_frame and get_locals only on the frames that can prove or disprove your theory.
Explain the root cause in five sentences or fewer. Name the function, file, and line.
Then name the most likely fix. Say which parts the tools showed and which parts you infer.`), nil
}

// A namespace is a DNS label. The check keeps other text out of the prompt.
func triagePrompt(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	list := "Call list_crashes."
	if ns := req.Params.Arguments["namespace"]; ns != "" {
		if !namespaceName.MatchString(ns) {
			return nil, fmt.Errorf("bad namespace %q", ns)
		}
		list = `Call list_crashes with the namespace "` + ns + `".`
	}
	return prompt("Triage recent crashes", "Use the corectx MCP tools. "+list+` Then:
1. Group the crashes that have the same CRASH line.
2. In each group, call compare_crashes on the oldest and the newest crash to confirm the same crash site.
3. Call get_card on one crash of each group.
Give a table with one row for each group: crash site, count, pods, first and last time.
Then say which group to fix first, and why.`), nil
}

func (h *handlers) addResources(s *mcp.Server) {
	s.AddResource(&mcp.Resource{URI: listURI, Name: "crashes", Title: "Recent crashes", MIMEType: "text/plain",
		Description: "The 20 newest crashes: ID, time, pod, and the CRASH line of the card."}, h.readList)
	s.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: cardPrefix + "{id}" + cardSuffix, Name: "card",
		Title: "Crash card", MIMEType: "text/markdown",
		Description: "The crash card of one crash. The ID comes from list_crashes."}, h.readCard)
	s.AddReceivingMiddleware(h.listCards)
}

// listCards adds the cards of the 20 newest crashes to each resources/list answer.
// It reads the store each time, so a new crash shows without a restart.
func (h *handlers) listCards(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		list, ok := res.(*mcp.ListResourcesResult)
		if err != nil || method != "resources/list" || !ok {
			return res, err
		}
		es, err := h.entries(ctx, "", 20)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			if !e.card {
				continue // list_crashes shows it as "no card"; a resource must be readable
			}
			title := clean(e.line+", "+e.namespace+"/"+e.pod, 120)
			// Claude Code shows the description in its @ menu, not the title.
			list.Resources = append(list.Resources, &mcp.Resource{URI: cardPrefix + e.id + cardSuffix,
				Name: "card-" + e.id, Title: title, Description: title, MIMEType: "text/markdown"})
		}
		return list, nil
	}
}

func contents(uri, mime, s string) *mcp.ReadResourceResult {
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: mime, Text: s}}}
}

func (h *handlers) readList(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	out, err := h.list(ctx, "", 0)
	if err != nil {
		return nil, err
	}
	return contents(req.Params.URI, "text/plain", out), nil
}

func (h *handlers) readCard(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	id, ok := strings.CutPrefix(uri, cardPrefix)
	if ok {
		id, ok = strings.CutSuffix(id, cardSuffix)
	}
	if !ok || checkID(id) != nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	card, err := h.store.Get(ctx, id, "card.md")
	if err != nil {
		return nil, mcp.ResourceNotFoundError(uri)
	}
	return contents(uri, "text/markdown", h.withBaseline(ctx, id, string(card))), nil
}
