package mcpserver

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const goodToken = "0123456789abcdef0123456789abcdef-test"

// headerTransport adds one Authorization header to each request.
type headerTransport struct{ value string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if h.value != "" {
		r.Header.Set("Authorization", h.value)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// httpServer starts the HTTP handler with a test crash, and returns its URL and log.
func httpServer(t *testing.T, token string) (string, *bytes.Buffer) {
	root := t.TempDir()
	writeCrash(t, root, "1796653023-10255", "demo", uafCrash("apply_fill"))
	var logs bytes.Buffer
	h, err := HTTPHandler(New(dirStore(root), t.TempDir()), token, log.New(&logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts.URL, &logs
}

// listCrashes connects with one Authorization header, and calls list_crashes.
func listCrashes(t *testing.T, url, auth string) (string, error) {
	tr := &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: headerTransport{auth}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), tr, nil)
	if err != nil {
		return "", err
	}
	defer cs.Close()
	got, _ := call(t, cs, "list_crashes", nil)
	return got, nil
}

// post sends one raw initialize request, and returns the status, the challenge, and the body.
func post(t *testing.T, url, auth string) (int, string, string) {
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("WWW-Authenticate"), string(body)
}

func TestTokenAccepted(t *testing.T) {
	url, _ := httpServer(t, goodToken)
	for _, auth := range []string{"Bearer " + goodToken, "bearer " + goodToken} {
		got, err := listCrashes(t, url, auth)
		if err != nil || !strings.Contains(got, "1796653023-10255") {
			t.Errorf("%q: %v\n%s", strings.Fields(auth)[0], err, got)
		}
	}
}

func TestTokenMissing(t *testing.T) {
	url, _ := httpServer(t, goodToken)
	code, challenge, _ := post(t, url, "")
	if code != http.StatusUnauthorized || !strings.HasPrefix(challenge, "Bearer") {
		t.Errorf("no header: status %d, WWW-Authenticate %q; want 401 and Bearer", code, challenge)
	}
}

func TestTokenWrong(t *testing.T) {
	url, _ := httpServer(t, goodToken)
	for _, auth := range []string{"Bearer wrong-token-0123456789abcdef0123456789", "Basic " + goodToken, goodToken, "Bearer " + goodToken + "x"} {
		if code, _, _ := post(t, url, auth); code != http.StatusUnauthorized {
			t.Errorf("%q...: status %d, want 401", auth[:8], code)
		}
	}
}

func TestTokenNotLogged(t *testing.T) {
	url, logs := httpServer(t, goodToken)
	var bodies strings.Builder
	for _, auth := range []string{"", "Bearer wrong-token-0123456789abcdef0123456789", "Basic " + goodToken} {
		_, challenge, body := post(t, url, auth)
		bodies.WriteString(challenge + body)
	}
	listCrashes(t, url, "Bearer "+goodToken)
	for name, text := range map[string]string{"log": logs.String(), "401 answers": bodies.String()} {
		if strings.Contains(text, goodToken) || strings.Contains(text, "wrong-token") {
			t.Errorf("the %s contain a token:\n%s", name, text)
		}
	}
}

func TestTokenTooShort(t *testing.T) {
	_, err := HTTPHandler(New(dirStore(t.TempDir()), t.TempDir()), "short-token", log.New(io.Discard, "", 0))
	if err == nil || !strings.Contains(err.Error(), "32") {
		t.Errorf("short token: error %v, want one that names the 32 character minimum", err)
	}
}

func TestTokenWhitespace(t *testing.T) {
	for _, token := range []string{goodToken + "\n", " " + goodToken, goodToken + "\r\n"} {
		_, err := HTTPHandler(New(dirStore(t.TempDir()), t.TempDir()), token, log.New(io.Discard, "", 0))
		if err == nil || !strings.Contains(err.Error(), "space") {
			t.Errorf("token %q: error %v, want one that names the spaces or newline", token[len(token)-2:], err)
		}
	}
}

func TestNoTokenWarns(t *testing.T) {
	url, logs := httpServer(t, "")
	got, err := listCrashes(t, url, "")
	if err != nil || !strings.Contains(got, "1796653023-10255") {
		t.Errorf("no token: %v\n%s", err, got)
	}
	if n := strings.Count(strings.ToLower(logs.String()), "warning"); n != 1 {
		t.Errorf("no token: %d warning lines, want 1. Log:\n%s", n, logs.String())
	}
}
