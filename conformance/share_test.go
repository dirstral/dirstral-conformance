package conformance_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

const shareTool = "dirstral_search_share"

var shareID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// TestSearchShareV1 exercises a real, explicitly opted-in endpoint. One valid
// search consumes budget. Provide a query with a known match in the share.
func TestSearchShareV1(t *testing.T) {
	endpoint, token := os.Getenv("DIRSTRAL_SHARE_URL"), os.Getenv("DIRSTRAL_SHARE_TOKEN")
	if endpoint == "" && token == "" {
		t.Skip("set DIRSTRAL_SHARE_URL and DIRSTRAL_SHARE_TOKEN to test the v1 share profile")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || token == "" {
		t.Fatal("an absolute DIRSTRAL_SHARE_URL and a separate DIRSTRAL_SHARE_TOKEN are required")
	}
	loopback := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		t.Fatal("share conformance requires HTTPS outside loopback")
	}
	path := strings.Split(u.Path, "/")
	n := len(path)
	if n < 4 || path[n-3] != "shares" || !shareID.MatchString(path[n-2]) || path[n-1] != "mcp" {
		t.Fatal("expected endpoint ending in /shares/{shareID}/mcp")
	}
	query := os.Getenv("DIRSTRAL_SHARE_QUERY")
	if query == "" {
		query = "archive"
	}

	post := func(method string, params map[string]any, auth string, status int, code int) map[string]any {
		t.Helper()
		message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if method != "notifications/initialized" {
			message["id"] = 42
		}
		body, err := json.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx(t), http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			t.Fatal("cannot make share request")
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		transport := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		resp, err := transport.Do(req)
		if err != nil {
			// A malformed response can echo the bearer grant in the error text.
			t.Fatalf("%s: share request failed (%T)", method, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status || resp.Header.Get("Mcp-Session-Id") != "" {
			t.Fatalf("%s: expected stateless HTTP %d, got %d (session supplied: %t)", method, status,
				resp.StatusCode, resp.Header.Get("Mcp-Session-Id") != "")
		}
		const limit = 1 << 20
		raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil || len(raw) > limit || bytes.Contains(raw, []byte(token)) {
			t.Fatalf("%s: unreadable, oversized or credential-bearing response", method)
		}
		if status != http.StatusOK {
			if status == http.StatusAccepted && len(raw) != 0 {
				t.Fatal("notification response carried a body")
			}
			return nil
		}
		media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		var reply struct {
			Version string         `json:"jsonrpc"`
			ID      int            `json:"id"`
			Result  map[string]any `json:"result"`
			Error   *rpcError      `json:"error"`
		}
		if media != "application/json" || json.Unmarshal(raw, &reply) != nil || reply.ID != 42 || reply.Version != "2.0" {
			t.Fatalf("%s: expected a correlated JSON-RPC 2.0 reply", method)
		}
		if code == 0 {
			if reply.Error != nil || reply.Result == nil {
				t.Fatalf("%s: expected a successful result", method)
			}
		} else if reply.Error == nil || reply.Error.Code != code || reply.Result != nil {
			t.Fatalf("%s: expected JSON-RPC error %d", method, code)
		}
		return reply.Result
	}

	empty := map[string]any{}
	for _, auth := range []string{"", token + "-invalid"} {
		post("tools/list", empty, auth, 401, 0)
	}
	init := post("initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    empty,
		"clientInfo":      map[string]string{"name": "dirstral-conformance", "version": "1"},
	}, token, 200, 0)
	if init["protocolVersion"] != protocolVersion || init["serverInfo"] == nil {
		t.Fatal("invalid share handshake")
	}
	post("notifications/initialized", empty, token, 202, 0)
	post("ping", empty, token, 200, 0)
	tools, _ := post("tools/list", empty, token, 200, 0)["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("expected one share tool, got %d", len(tools))
	}
	tool, _ := tools[0].(map[string]any)
	if tool["name"] != shareTool {
		t.Fatal("unexpected share tool")
	}
	for _, name := range []string{"inputSchema", "outputSchema"} {
		schema, _ := tool[name].(map[string]any)
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Fatalf("expected a closed object for %s", name)
		}
	}
	post("resources/list", empty, token, 200, -32601)
	post("tools/call", map[string]any{"name": "dir2mcp_open_file", "arguments": empty}, token, 200, -32602)
	for _, args := range []map[string]any{
		{}, {"query": " "}, {"query": strings.Repeat("x", 513)},
		{"query": query, "k": 0}, {"query": query, "k": 21}, {"query": query, "path_prefix": "other/"},
	} {
		post("tools/call", map[string]any{"name": shareTool, "arguments": args}, token, 200, -32602)
	}

	call := map[string]any{"name": shareTool, "arguments": map[string]any{"query": query, "k": 2}}
	post("tools/call", call, "", 401, 0)
	res := post("tools/call", call, token, 200, 0)
	content, _ := res["content"].([]any)
	if len(content) == 0 || res["isError"] == true {
		t.Fatal("expected successful MCP content")
	}
	out, _ := res["structuredContent"].(map[string]any)
	if len(out) != 5 || out["share"] != path[n-2] {
		t.Fatal("wrong share or unexpected output fields")
	}
	for _, key := range []string{"publisher", "revision"} {
		value, _ := out[key].(string)
		if !shareID.MatchString(value) {
			t.Fatalf("invalid %s", key)
		}
	}
	if _, ok := out["indexing_complete"].(bool); !ok {
		t.Fatal("missing indexing_complete flag")
	}
	hits, _ := out["hits"].([]any)
	if len(hits) == 0 || len(hits) > 2 {
		t.Fatalf("got %d hits, expected 1 or 2; supply a known match in DIRSTRAL_SHARE_QUERY", len(hits))
	}
	for _, hit := range hits {
		checkShareHit(t, hit)
	}
}

func checkShareHit(t *testing.T, item any) {
	t.Helper()
	hit, _ := item.(map[string]any)
	asset, _ := hit["asset_id"].(string)
	_, number := hit["score"].(float64)
	if len(hit) != 8 || !shareID.MatchString(asset) || !number {
		t.Fatal("invalid share asset ID, score or field set")
	}
	for key, maxChars := range map[string]int{"snippet": 480, "title": 512, "owner": 512, "license": 512, "rep_type": 0} {
		s, _ := hit[key].(string)
		if strings.TrimSpace(s) == "" || (maxChars > 0 && utf8.RuneCountInString(s) > maxChars) {
			t.Fatalf("invalid share hit %s", key)
		}
	}
	span, _ := hit["span"].(map[string]any)
	if derivation, ok := span["derivation"]; ok {
		if derivation != "observed" && derivation != "generated" {
			t.Fatal("invalid span derivation")
		}
		delete(span, "derivation")
	}
	coordinate := func(key string) int {
		t.Helper()
		f, ok := span[key].(float64)
		if !ok || f < 0 || f != float64(int(f)) {
			t.Fatalf("invalid coordinate %s", key)
		}
		return int(f)
	}
	switch span["kind"] {
	case "lines":
		if len(span) == 3 && coordinate("start_line") >= 1 && coordinate("end_line") >= coordinate("start_line") {
			return
		}
	case "page":
		if len(span) == 2 && coordinate("page") >= 1 {
			return
		}
	case "time":
		if len(span) == 3 && coordinate("end_ms") > coordinate("start_ms") {
			return
		}
	case "document":
		if len(span) == 1 {
			return
		}
	}
	t.Fatal("invalid span or non-public span fields")
}
