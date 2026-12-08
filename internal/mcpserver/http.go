package mcpserver

import (
	"crypto/subtle"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const minTokenLen = 32

// HTTPHandler serves srv over Streamable HTTP. With a token, each request must send
// "Authorization: Bearer <token>". Without one, the server accepts every request and
// logs one warning.
func HTTPHandler(srv *mcp.Server, token string, logger *log.Logger) (http.Handler, error) {
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	if token == "" {
		logger.Print("warning: CORECTX_MCP_TOKEN is not set, so the MCP server accepts every request")
		return h, nil
	}
	if len(token) < minTokenLen {
		return nil, fmt.Errorf("CORECTX_MCP_TOKEN has %d characters; it needs %d or more", len(token), minTokenLen)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, got, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="corectx"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}), nil
}
