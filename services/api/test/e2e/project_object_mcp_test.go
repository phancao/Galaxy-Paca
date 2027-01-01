package e2e_test

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// mcpSession talks to the real Paca MCP server (apps/mcp) over stdio, signed
// in with one person's API key.
type mcpSession struct {
	t     *testing.T
	in    io.Writer
	out   chan []byte
	calls int
}

func startMCP(t *testing.T, o ownerClient) *mcpSession {
	t.Helper()
	entry, err := filepath.Abs("../../../../apps/mcp/build/index.js")
	if err != nil {
		t.Fatalf("resolve the MCP server: %v", err)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Skip("apps/mcp is not built: run `bun install && bun run build` there")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	_, key := createAPIKey(t, o.env, o.client, o.token, "mcp")
	cmd := exec.CommandContext(t.Context(), node, entry) //nolint:gosec // fixed path inside the repository
	cmd.Env = append(os.Environ(), "PACA_API_KEY="+key, "PACA_API_URL="+o.env.base)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("MCP stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("MCP stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the MCP server: %v", err)
	}
	session := &mcpSession{t: t, in: stdin, out: make(chan []byte, 16)}
	go func() {
		defer close(session.out)
		lines := bufio.NewScanner(stdout)
		lines.Buffer(nil, 16<<20)
		for lines.Scan() {
			session.out <- append([]byte(nil), lines.Bytes()...)
		}
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	if _, failure := session.request("initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "e2e", "version": "1"},
	}); failure != "" {
		t.Fatalf("initialize: %s", failure)
	}
	session.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return session
}

func (s *mcpSession) send(message map[string]any) {
	s.t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		s.t.Fatalf("encode MCP message: %v", err)
	}
	if _, err := s.in.Write(append(raw, '\n')); err != nil {
		s.t.Fatalf("write to the MCP server: %v", err)
	}
}

// request returns the result, or the error the server answered with.
func (s *mcpSession) request(method string, params map[string]any) (result json.RawMessage, failure string) {
	s.t.Helper()
	s.calls++
	s.send(map[string]any{"jsonrpc": "2.0", "id": s.calls, "method": method, "params": params})
	deadline := time.After(30 * time.Second)
	for {
		select {
		case line, open := <-s.out:
			if !open {
				s.t.Fatalf("the MCP server stopped during %s", method)
			}
			var message struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(line, &message) != nil || message.ID != s.calls {
				continue
			}
			if message.Error != nil {
				return nil, message.Error.Message
			}
			return message.Result, ""
		case <-deadline:
			s.t.Fatalf("no answer to %s", method)
		}
	}
}

var idsInText = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

// tool calls one tool. The text comes back without ids, which differ between
// any two requests.
func (s *mcpSession) tool(name string, args map[string]any) (failed bool, text string) {
	s.t.Helper()
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	raw, failure := s.request("tools/call", map[string]any{"name": name, "arguments": args})
	if failure != "" {
		return true, idsInText.ReplaceAllString(failure, "<id>")
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		s.t.Fatalf("%s: decode %s: %v", name, raw, err)
	}
	var parts []string
	for _, content := range result.Content {
		parts = append(parts, content.Text)
	}
	return result.IsError, idsInText.ReplaceAllString(strings.Join(parts, "\n"), "<id>")
}

func TestE2EProjectObjects_MCPToolsRefuseObjectsOfAnotherProject(t *testing.T) {
	env := newE2EEnv(t)
	alice := seedProjectOwner(t, env, "alice")
	bob := seedProjectOwner(t, env, "bob")
	mine := seedProjectObjects(t, alice, "alpha")
	theirs := seedProjectObjects(t, bob, "beta")
	mcp := startMCP(t, alice)
	p, f := mine.params, theirs.params

	// The argument named by foreign is set to the other project's object, then
	// to an id nobody has; child arguments follow their parent.
	tools := []struct {
		name    string
		args    map[string]any
		foreign map[string]string // argument → path parameter of the other project
	}{
		{"get_task", nil, map[string]string{"taskId": "taskId"}},
		{"update_task", map[string]any{"title": "renamed"}, map[string]string{"taskId": "taskId"}},
		{"update_task", map[string]any{"taskId": p["taskId"]}, map[string]string{"sprintId": "sprintId"}},
		{"create_task", map[string]any{"title": "new"}, map[string]string{"sprintId": "sprintId"}},
		{"delete_task", nil, map[string]string{"taskId": "taskId"}},
		{"list_task_activities", nil, map[string]string{"taskId": "taskId"}},
		{"add_task_comment", map[string]any{"content": "hello"}, map[string]string{"taskId": "taskId"}},
		{"update_task_comment", map[string]any{"content": "hello"}, map[string]string{"taskId": "taskId", "commentId": "commentId"}},
		{"update_task_comment", map[string]any{"content": "hello", "taskId": p["taskId"]}, map[string]string{"commentId": "commentId"}},
		{"delete_task_comment", nil, map[string]string{"taskId": "taskId", "commentId": "commentId"}},
		{"delete_task_comment", map[string]any{"taskId": p["taskId"]}, map[string]string{"commentId": "commentId"}},
		{"list_task_links", nil, map[string]string{"taskId": "taskId"}},
		{"create_task_link", map[string]any{"linkType": "blocks", "targetTaskId": p["taskId"]}, map[string]string{"taskId": "taskId"}},
		{"create_task_link", map[string]any{"linkType": "blocks", "taskId": p["taskId"]}, map[string]string{"targetTaskId": "taskId"}},
		{"delete_task_link", nil, map[string]string{"taskId": "taskId", "linkId": "linkId"}},
		{"delete_task_link", map[string]any{"taskId": p["taskId"]}, map[string]string{"linkId": "linkId"}},
		{"list_task_attachments", nil, map[string]string{"taskId": "taskId"}},
		{"get_attachment_download_url", nil, map[string]string{"taskId": "taskId", "attachmentId": "attachmentId"}},
		{"get_attachment_download_url", map[string]any{"taskId": p["taskId"]}, map[string]string{"attachmentId": "attachmentId"}},
		{"delete_task_attachment", map[string]any{"taskId": p["taskId"]}, map[string]string{"attachmentId": "attachmentId"}},
		{"get_sprint", nil, map[string]string{"sprintId": "sprintId"}},
		{"complete_sprint", nil, map[string]string{"sprintId": "sprintId"}},
		{"list_task_positions", nil, map[string]string{"viewId": "viewId"}},
	}
	before := tableCounts(t, env)
	for _, tool := range tools {
		var names []string
		for name := range tool.foreign {
			names = append(names, name)
		}
		t.Run(tool.name+" foreign "+strings.Join(names, "+"), func(t *testing.T) {
			call := func(value func(param string) string) (bool, string) {
				args := map[string]any{"projectId": p["projectId"]}
				for name, arg := range tool.args {
					args[name] = arg
				}
				for name, param := range tool.foreign {
					args[name] = value(param)
				}
				return mcp.tool(tool.name, args)
			}
			missingFailed, missing := call(func(string) string { return uuid.NewString() })
			if !missingFailed || !strings.Contains(missing, "404") {
				t.Errorf("missing object: expected a 404 error, got %s", missing)
			}
			if failed, text := call(func(param string) string { return f[param] }); !failed || text != missing {
				t.Errorf("object of another project: got %s\nmissing object gets %s", text, missing)
			}
		})
	}
	after := tableCounts(t, env)
	for table, print := range after {
		// Signing a request with an API key records when it was last used.
		if before[table] != print && table != "api_keys" {
			t.Errorf("refused tool calls changed table %s", table)
		}
	}

	t.Run("own objects still work", func(t *testing.T) {
		for _, tool := range []struct {
			name string
			args map[string]any
		}{
			{"get_task", map[string]any{"taskId": p["taskId"]}},
			{"list_task_activities", map[string]any{"taskId": p["taskId"]}},
			{"add_task_comment", map[string]any{"taskId": p["taskId"], "content": "hello"}},
			{"list_task_links", map[string]any{"taskId": p["taskId"]}},
			{"update_task", map[string]any{"taskId": p["taskId"], "sprintId": p["sprintId"]}},
			{"delete_task_link", map[string]any{"taskId": p["taskId"], "linkId": p["linkId"]}},
			{"delete_task_comment", map[string]any{"taskId": p["taskId"], "commentId": p["commentId"]}},
			{"get_sprint", map[string]any{"sprintId": p["sprintId"]}},
			{"list_task_positions", map[string]any{"viewId": p["viewId"]}},
		} {
			tool.args["projectId"] = p["projectId"]
			if failed, text := mcp.tool(tool.name, tool.args); failed {
				t.Errorf("%s: %s", tool.name, text)
			}
		}
	})
}
