package mcpserver

import (
	"log"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPHandler serves srv over Streamable HTTP.
func HTTPHandler(srv *mcp.Server, token string, logger *log.Logger) (http.Handler, error) {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil), nil
}
