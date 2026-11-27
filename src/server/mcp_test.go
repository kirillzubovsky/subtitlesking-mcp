package server

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

func doMCP(method, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/mcp", strings.NewReader(body))
	req.RemoteAddr = "203.0.113.7:4444"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handleMCP(rec, req)
	return rec
}

func TestMCPGetReturns405(t *testing.T) {
	buf := captureLog(t)
	rec := doMCP(http.MethodGet, "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "POST" {
		t.Fatalf("Allow header = %q, want POST", got)
	}
	if strings.Contains(rec.Body.String(), "streamable-http") {
		t.Fatalf("GET still returns the discovery doc: %s", rec.Body.String())
	}
	if buf.Len() != 0 {
		t.Fatalf("GET should not emit rpc log lines, got %q", buf.String())
	}
}

func TestMCPDeleteReturns405(t *testing.T) {
	rec := doMCP(http.MethodDelete, "")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("DELETE /mcp = %d Allow=%q, want 405 Allow=POST", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestMCPOptionsStillOK(t *testing.T) {
	rec := doMCP(http.MethodOptions, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("OPTIONS /mcp status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); strings.Contains(got, "GET") || !strings.Contains(got, "POST") {
		t.Fatalf("Access-Control-Allow-Methods = %q", got)
	}
}

func TestMCPPostHandshakeUnchanged(t *testing.T) {
	captureLog(t)
	rec := doMCP(http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d", rec.Code)
	}
	var resp mcpResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Error != nil || resp.Result == nil {
		t.Fatalf("initialize bad response: %s", rec.Body.String())
	}

	rec = doMCP(http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", rec.Code)
	}

	rec = doMCP(http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"start_upload"`) {
		t.Fatalf("tools/list = %d %s", rec.Code, rec.Body.String())
	}
}

func TestMCPLogsMethodAndToolOnly(t *testing.T) {
	buf := captureLog(t)
	doMCP(http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	// Unknown tool: exercises the tools/call path without touching the DB.
	doMCP(http.MethodPost, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"no_such_tool","arguments":{"auth_token":"SECRET123"}}}`)
	out := buf.String()
	for _, want := range []string{
		"mcp: rpc method=tools/list ip=203.0.113.7",
		"mcp: rpc method=tools/call tool=no_such_tool ip=203.0.113.7",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q; got:\n%s", want, out)
		}
	}
	if strings.Contains(out, "SECRET123") || strings.Contains(out, "arguments") {
		t.Errorf("log leaked arguments: %s", out)
	}
}

func TestSummarizeMCPBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []mcpLogEntry
	}{
		{"single", `{"method":"initialize","params":{"x":1}}`, []mcpLogEntry{{method: "initialize"}}},
		{"tools/call", `{"method":"tools/call","params":{"name":"get_transcript","arguments":{"auth_token":"1"}}}`, []mcpLogEntry{{method: "tools/call", tool: "get_transcript"}}},
		{"tools/call no name", `{"method":"tools/call"}`, []mcpLogEntry{{method: "tools/call", tool: "<none>"}}},
		{"params not object", `{"method":"ping","params":[1,2]}`, []mcpLogEntry{{method: "ping"}}},
		{"batch", `[{"method":"tools/list"},{"method":"tools/call","params":{"name":"start_upload"}}]`, []mcpLogEntry{{method: "batch:tools/list"}, {method: "batch:tools/call", tool: "start_upload"}}},
		{"empty batch", `[]`, []mcpLogEntry{{method: "<empty-batch>"}}},
		{"invalid", `{not json`, []mcpLogEntry{{method: "<invalid-json>"}}},
		{"invalid batch", `[{"method":`, []mcpLogEntry{{method: "<invalid-json>"}}},
		{"empty", `   `, []mcpLogEntry{{method: "<empty>"}}},
		{"no method", `{"id":1}`, []mcpLogEntry{{method: "<none>"}}},
		{"log injection", "{\"method\":\"evil\\nmcp: rpc method=fake\"}", []mcpLogEntry{{method: "evil?mcp??rpc?method?fake"}}},
	}
	for _, c := range cases {
		got := summarizeMCPBody([]byte(c.body))
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s[%d]: got %+v want %+v", c.name, i, got[i], c.want[i])
			}
		}
	}
}

func TestMCPInvalidJSONStillParseError(t *testing.T) {
	buf := captureLog(t)
	rec := doMCP(http.MethodPost, `{oops`)
	if !strings.Contains(rec.Body.String(), "-32700") {
		t.Fatalf("invalid JSON response = %s", rec.Body.String())
	}
	if !strings.Contains(buf.String(), "method=<invalid-json>") {
		t.Fatalf("invalid JSON not logged: %q", buf.String())
	}
}
