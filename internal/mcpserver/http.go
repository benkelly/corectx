package mcpserver

import (
	"crypto/sha256"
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
	if strings.TrimSpace(token) != token {
		return nil, fmt.Errorf("CORECTX_MCP_TOKEN starts or ends with spaces or a newline; remove them, for example with kubectl create secret --from-literal")
	}
	if len(token) < minTokenLen {
		return nil, fmt.Errorf("CORECTX_MCP_TOKEN has %d characters; it needs %d or more", len(token), minTokenLen)
	}
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, got, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		// Compare the sums, so that the time does not show the token length.
		sum := sha256.Sum256([]byte(got))
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="corectx"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}), nil
}
