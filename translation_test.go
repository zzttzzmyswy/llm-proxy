package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// setRoute pins one routing entry on the active scheme, keeping the rest. The
// scheme is restored by withScheme's cleanup.
func setRoute(t *testing.T, alias, model, upstream string) {
	t.Helper()
	s := ensureScheme(t)
	if s.Routes == nil {
		s.Routes = map[string]RouteEntry{}
	}
	if s.DeclaredRoutes == nil {
		s.DeclaredRoutes = map[string]bool{}
	}
	s.Routes[alias] = RouteEntry{Model: model}
	s.DeclaredRoutes[alias] = true
	// Mirror the loader: an undeclared haiku follows sonnet. Without this the
	// helper would publish a scheme the loader can never produce.
	if alias == "sonnet" {
		if _, declared := s.DeclaredRoutes["haiku"]; !declared {
			s.Routes["haiku"] = s.Routes["sonnet"]
		}
	}
}

// withOpenAIUpstream publishes an openai text upstream (and the matching chat
// passthrough) at a test server, which is how the protocol-translation path is
// exercised.
func withOpenAIUpstream(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	withSchemeChat(t, srv.URL)
	return srv
}

// ssePayloadsAll returns the data: JSON of every event whose event: label matches.
func ssePayloadsAll(stream, wantEvent string) []string {
	var curEvent, curData string
	var out []string
	for _, line := range strings.Split(stream, "\n") {
		if line == "" {
			if curEvent == wantEvent {
				out = append(out, curData)
			}
			curEvent, curData = "", ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
		if strings.HasPrefix(line, "data:") {
			d := strings.TrimPrefix(line, "data:")
			if strings.HasPrefix(d, " ") {
				d = d[1:]
			}
			curData = d
		}
	}
	if curEvent == wantEvent {
		out = append(out, curData)
	}
	return out
}

// loadConfig decodes both routing forms: a plain model string and a table with
// supports_image.
func TestLoadConfigParsesBothRouteForms(t *testing.T) {
	withTempConfig(t, testMainTOML, `protocol = "anthropic"
url = "https://anthropic.example/api"
key = "sk"

[routing]
sonnet = "DeepSeek-V4-Flash-0731"
opus = "GLM-5.3"
flash = { model = "glm-5.3-flash", supports_image = true }
`)

	s := currentScheme()
	if e := s.Routes["sonnet"]; e.Model != "DeepSeek-V4-Flash-0731" {
		t.Fatalf("a string route must decode, got %+v", e)
	}
	if e := s.Routes["flash"]; e.Model != "glm-5.3-flash" || !e.SupportsImage {
		t.Fatalf("a table route must decode with its image flag, got %+v", e)
	}
	if e := s.Routes["haiku"]; e.Model != s.Routes["sonnet"].Model {
		t.Fatalf("haiku must default to the sonnet target, got %+v", e)
	}
}

// A malformed routing entry must not abort config loading: it is skipped with a
// warning and the rest of the table survives.
func TestLoadConfigSkipsInvalidRoutingEntry(t *testing.T) {
	withTempConfig(t, testMainTOML, `protocol = "anthropic"
url = "https://anthropic.example/api"
key = "sk"

[routing]
sonnet = "DeepSeek-V4-Flash-0731"
flash = 42
`)

	s := currentScheme()
	if e, ok := s.Routes["flash"]; ok {
		t.Fatalf("an invalid entry must be skipped, got %+v", e)
	}
	if e := s.Routes["sonnet"]; e.Model == "" {
		t.Fatal("valid entries must survive an invalid sibling")
	}
}

// routeTarget resolves: exact fixed keys via the legacy fields, custom aliases
// via the config table (exact match wins), and composed sonnet/opus/haiku names
// via substring matching like before.
func TestRouteTargetResolution(t *testing.T) {
	setRoute(t, "sonnet", "DeepSeek-V4-Flash-0731", "")
	setRoute(t, "opus", "GLM-5.3", "")
	setRoute(t, "haiku", "DeepSeek-V4-Flash-0731", "")
	setRoute(t, "flash", "glm-5.3-flash", "")
	setRoute(t, "main", "GLM-5.3", "")

	if tr := snapshotConfig().routeTarget("flash"); tr.Model != "glm-5.3-flash" {
		t.Fatalf("custom alias route must win, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("sonnet"); tr.Model != "DeepSeek-V4-Flash-0731" {
		t.Fatalf("a declared alias must resolve through the table, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("main"); tr.Model != "GLM-5.3" {
		t.Fatalf("string table entry must decode, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("unknown-model"); tr.Model != "unknown-model" {
		t.Fatalf("an undeclared alias must pass through under its own name, got %+v", tr)
	}

	// Claude Code never asks for the bare family name: it sends the full model
	// id, so a scheme that maps only sonnet/opus/haiku has to still resolve.
	if tr := snapshotConfig().routeTarget("claude-sonnet-4"); tr.Model != "DeepSeek-V4-Flash-0731" {
		t.Fatalf("a composed sonnet name must resolve to the sonnet target, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("claude-opus-4-5"); tr.Model != "GLM-5.3" {
		t.Fatalf("a composed opus name must resolve to the opus target, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("claude-haiku-4-5"); tr.Model != "DeepSeek-V4-Flash-0731" {
		t.Fatalf("a composed haiku name must resolve to the haiku target, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("claude-3-5-sonnet-20241022"); tr.Model != "DeepSeek-V4-Flash-0731" {
		t.Fatalf("an older composed sonnet name must resolve too, got %+v", tr)
	}
}

// A family alias the scheme does not declare must not borrow a sibling's target:
// a scheme that maps only sonnet has no answer for an opus request, so the name is
// forwarded as written rather than silently served by the sonnet model.
func TestRouteTargetUndeclaredFamilyPassesThrough(t *testing.T) {
	setRoute(t, "sonnet", "sonnet-target", "")

	if tr := snapshotConfig().routeTarget("claude-opus-4-5"); tr.Model != "claude-opus-4-5" {
		t.Fatalf("an undeclared opus must pass through, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("claude-sonnet-4-5"); tr.Model != "sonnet-target" {
		t.Fatalf("a declared sonnet must still resolve, got %+v", tr)
	}
	// haiku is the documented exception: it inherits sonnet, so it resolves.
	if tr := snapshotConfig().routeTarget("claude-haiku-4-5"); tr.Model != "sonnet-target" {
		t.Fatalf("haiku must fall back to sonnet, got %+v", tr)
	}
}

// A scheme that declares nothing at all forwards every name unchanged.
func TestRouteTargetWithNoTablePassesEverythingThrough(t *testing.T) {
	withScheme(t, testScheme(anthropicTextUpstream("http://127.0.0.1:1"), nil))

	for _, model := range []string{"claude-sonnet-4-5", "claude-opus-4-5", "claude-haiku-4-5", "sonnet", "my-model"} {
		if tr := snapshotConfig().routeTarget(model); tr.Model != model {
			t.Fatalf("an empty table must forward %q unchanged, got %+v", model, tr)
		}
	}
}

// The builtin aliases accept table form exactly like custom aliases, and an
// undeclared haiku inherits sonnet's target.
func TestLoadConfigParsesBuiltinAliasTableRoute(t *testing.T) {
	withTempConfig(t, testMainTOML, `protocol = "anthropic"
url = "https://anthropic.example/api"
key = "sk"

[routing]
opus = "GLM-5.3"
sonnet = { model = "glm-5.3-flash", supports_image = true }
`)

	if tr := snapshotConfig().routeTarget("sonnet"); tr.Model != "glm-5.3-flash" || !tr.SupportsImage {
		t.Fatalf("table-form sonnet must decode, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("haiku"); tr.Model != "glm-5.3-flash" || !tr.SupportsImage {
		t.Fatalf("haiku must inherit sonnet's whole target, got %+v", tr)
	}
	if tr := snapshotConfig().routeTarget("opus"); tr.Model != "GLM-5.3" {
		t.Fatalf("string-form opus must decode, got %+v", tr)
	}
}

// openAICompletionsURL must not double-append the path when the configured URL
// already carries the full /chat/completions endpoint.
func TestOpenAICompletionsURLNoDoubleAppend(t *testing.T) {
	full := reqConfig{up: testUpstream("t", protocolOpenAI, "https://api.sophnet.com/v1/chat/completions")}
	if got := full.openAICompletionsURL(); got != "https://api.sophnet.com/v1/chat/completions" {
		t.Fatalf("full endpoint must be used as-is, got %q", got)
	}

	base := reqConfig{up: testUpstream("t", protocolOpenAI, "https://www.sophnet.com/api/open-apis/openai")}
	if got := base.openAICompletionsURL(); got != "https://www.sophnet.com/api/open-apis/openai/v1/chat/completions" {
		t.Fatalf("base URL must get the path appended, got %q", got)
	}
}

// A plain-text Anthropic request must become an OpenAI request: system field to a
// system message, stop_sequences to stop, thinking dropped, model replaced.
func TestAnthropicToOpenAIRequestText(t *testing.T) {
	var req map[string]interface{}
	if err := json.Unmarshal([]byte(`{
		"model":"flash","max_tokens":2048,"temperature":0.5,
		"system":"你是一位助手",
		"stop_sequences":["stop here"],
		"stream":true,
		"messages":[
			{"role":"user","content":[{"type":"text","text":"你好"}]},
			{"role":"assistant","content":[{"type":"text","text":"你好！"}]}
		]
	}`), &req); err != nil {
		t.Fatal(err)
	}

	out := anthropicToOpenAIRequest(req, "glm-5.3-flash")

	if out["model"] != "glm-5.3-flash" {
		t.Fatalf("model must be replaced with the openai target, got %v", out["model"])
	}
	msgs, _ := out["messages"].([]interface{})
	if len(msgs) != 3 {
		t.Fatalf("expected system+user+assistant = 3 messages, got %d", len(msgs))
	}
	sys := msgs[0].(map[string]interface{})
	if sys["role"] != "system" || sys["content"] != "你是一位助手" {
		t.Fatalf("system field must become the first system message, got %+v", sys)
	}
	if out["max_tokens"] != float64(2048) || out["temperature"] != 0.5 || out["stream"] != true {
		t.Fatalf("scalar fields must be carried over: %v", out)
	}
	if out["stop"] == nil {
		t.Fatal("stop_sequences must map to stop")
	}
	if _, has := out["stop_sequences"]; has {
		t.Fatal("stop_sequences key must be renamed to stop")
	}
	if _, has := out["thinking"]; has {
		t.Fatal("thinking param must be dropped")
	}
	user := msgs[1].(map[string]interface{})
	if user["role"] != "user" || user["content"] != "你好" {
		t.Fatalf("text-only content must collapse to a string, got %+v", user)
	}
	assistant := msgs[2].(map[string]interface{})
	if assistant["role"] != "assistant" || assistant["content"] != "你好！" {
		t.Fatalf("assistant text must collapse to a string, got %+v", assistant)
	}
}

// An Anthropic image block must become an OpenAI image_url part with a data URL,
// and text siblings keep their order next to it.
func TestAnthropicToOpenAIRequestImage(t *testing.T) {
	var req map[string]interface{}
	if err := json.Unmarshal([]byte(`{
		"model":"flash","max_tokens":64,
		"messages":[{"role":"user","content":[
			{"type":"text","text":"看图"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}},
			{"type":"text","text":"描述它"}
		]}]
	}`), &req); err != nil {
		t.Fatal(err)
	}

	out := anthropicToOpenAIRequest(req, "glm-5.3-flash")
	msgs := out["messages"].([]interface{})
	content := msgs[0].(map[string]interface{})["content"].([]interface{})
	if len(content) != 3 {
		t.Fatalf("expected 3 content parts, got %d: %v", len(content), content)
	}
	img := content[1].(map[string]interface{})
	if img["type"] != "image_url" {
		t.Fatalf("image block must become image_url part, got %+v", img)
	}
	u := img["image_url"].(map[string]interface{})
	if u["url"] != "data:image/png;base64,QUJD" {
		t.Fatalf("image source must become a data URL, got %v", u["url"])
	}
}

// Tool calls must round-trip: tools → OpenAI function tools, tool_use → tool_calls,
// tool_result → role=tool message, thinking blocks stripped.
func TestAnthropicToOpenAIRequestTools(t *testing.T) {
	var req map[string]interface{}
	if err := json.Unmarshal([]byte(`{
		"model":"flash","max_tokens":64,
		"tools":[{"name":"bash","description":"运行命令","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}],
		"messages":[
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"chain","signature":"sig"},
				{"type":"text","text":"我来运行"},
				{"type":"tool_use","id":"tu_1","name":"bash","input":{"command":"ls"}}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":[{"type":"text","text":"ok"}]}]}
		]
	}`), &req); err != nil {
		t.Fatal(err)
	}

	out := anthropicToOpenAIRequest(req, "glm-5.3-flash")

	tools := out["tools"].([]interface{})
	t0 := tools[0].(map[string]interface{})
	if t0["type"] != "function" {
		t.Fatalf("anthropic tool must become an OpenAI function tool, got %+v", t0)
	}
	fn := t0["function"].(map[string]interface{})
	if fn["name"] != "bash" || fn["parameters"] == nil {
		t.Fatalf("function tool must carry name and parameters, got %+v", fn)
	}

	msgs := out["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("expected assistant + tool = 2 messages, got %d", len(msgs))
	}
	asst := msgs[0].(map[string]interface{})
	tcs := asst["tool_calls"].([]interface{})
	tc := tcs[0].(map[string]interface{})
	tfn := tc["function"].(map[string]interface{})
	if tc["id"] != "tu_1" || tfn["name"] != "bash" || tfn["arguments"] != `{"command":"ls"}` {
		t.Fatalf("tool_calls must carry id/name/arguments, got %+v", tc)
	}
	if asst["content"] != "我来运行" {
		t.Fatalf("assistant text must be preserved next to tool_calls, got %v", asst["content"])
	}
	tool := msgs[1].(map[string]interface{})
	if tool["role"] != "tool" || tool["tool_call_id"] != "tu_1" || tool["content"] != "ok" {
		t.Fatalf("tool_result must become a role=tool message, got %+v", tool)
	}
	if strings.Contains(string(mustJSON(t, out)), "thinking") {
		t.Fatal("thinking blocks must be stripped from the translated request")
	}
}

// Regression (MYS-3295): an image nested in an Anthropic tool_result must not be
// translated into an image_url part of the role=tool message. OpenAI's chat schema
// carries text only there, so a gateway that relays the request back into the
// Messages API rejects the whole call with
// "messages.N.content.0.tool_result.content.0: Input tag 'image_url' found using
// 'type' does not match any of the expected tags: ...", which Claude Code surfaces
// as "API Error: 400" for the entire conversation. The image is hoisted into a
// user message that follows the tool result instead.
func TestToolResultImageHoistedOutOfToolMessage(t *testing.T) {
	var req map[string]interface{}
	if err := json.Unmarshal([]byte(`{
		"model":"m","max_tokens":64,
		"messages":[
			{"role":"assistant","content":[
				{"type":"tool_use","id":"tu_img","name":"Read","input":{"file_path":"/tmp/a.png"}},
				{"type":"tool_use","id":"tu_tty","name":"Bash","input":{"command":"ls"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"tu_img","content":[
					{"type":"text","text":"/tmp/a.png"},
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}
				]},
				{"type":"tool_result","tool_use_id":"tu_tty","content":[{"type":"text","text":"ok"}]}
			]}
		]
	}`), &req); err != nil {
		t.Fatal(err)
	}

	out := anthropicToOpenAIRequest(req, "m")
	msgs := out["messages"].([]interface{})
	if len(msgs) != 4 {
		t.Fatalf("expected assistant + 2 tool + hoisted image message, got %d: %s", len(msgs), mustJSON(t, out))
	}

	for i := 1; i <= 2; i++ {
		tool := msgs[i].(map[string]interface{})
		if tool["role"] != "tool" {
			t.Fatalf("msg %d must stay a role=tool message, got %+v", i, tool)
		}
		if strings.Contains(string(mustJSON(t, tool)), "image_url") {
			t.Fatalf("a tool message must never carry an image part, got %+v", tool)
		}
	}
	if got := msgs[1].(map[string]interface{})["content"]; got != "/tmp/a.png" {
		t.Fatalf("the tool message must keep only its text content, got %v", got)
	}
	if got := msgs[2].(map[string]interface{})["content"]; got != "ok" {
		t.Fatalf("a text-only tool_result must be untouched, got %v", got)
	}

	hoisted := msgs[3].(map[string]interface{})
	if hoisted["role"] != "user" {
		t.Fatalf("hoisted tool images must travel in a user message, got %+v", hoisted)
	}
	parts, ok := hoisted["content"].([]interface{})
	if !ok {
		t.Fatalf("the hoisted message must carry part array content, got %+v", hoisted["content"])
	}
	var sawImage bool
	for _, p := range parts {
		b, _ := p.(map[string]interface{})
		if b == nil || b["type"] != "image_url" {
			continue
		}
		sawImage = true
		u, _ := b["image_url"].(map[string]interface{})
		if u["url"] != "data:image/png;base64,QUJD" {
			t.Fatalf("the hoisted image must keep its data URL, got %v", u["url"])
		}
	}
	if !sawImage {
		t.Fatalf("the hoisted user message must carry the image, got %+v", parts)
	}
}

// A tool_result holding only text must not grow an extra user message: the
// hoisting path above only fires when an image was actually present.
func TestToolResultWithoutImageAddsNoUserMessage(t *testing.T) {
	var req map[string]interface{}
	if err := json.Unmarshal([]byte(`{
		"model":"m","max_tokens":64,
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"ls"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":[{"type":"text","text":"ok"}]}]}
		]
	}`), &req); err != nil {
		t.Fatal(err)
	}
	out := anthropicToOpenAIRequest(req, "m")
	msgs := out["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("a text-only tool_result must translate to exactly assistant + tool, got %d: %s", len(msgs), mustJSON(t, out))
	}
}

func TestReviewParallelImageAttribution(t *testing.T) {
	translate := func(imageOwner string) string {
		var results []interface{}
		for _, id := range []string{"read_A", "read_B"} {
			content := []interface{}{map[string]interface{}{"type": "text", "text": "ok"}}
			if id == imageOwner {
				content = append(content, map[string]interface{}{
					"type":   "image",
					"source": map[string]interface{}{"type": "base64", "media_type": "image/png", "data": "QUJD"},
				})
			}
			results = append(results, map[string]interface{}{"type": "tool_result", "tool_use_id": id, "content": content})
		}
		return string(mustJSON(t, convertUserMessage(results)))
	}
	if a, b := translate("read_A"), translate("read_B"); a == b {
		t.Fatalf("different tool image owners produce identical messages: %s", a)
	}
}

func TestParallelToolResultImageGroupsPreserveOrder(t *testing.T) {
	var req map[string]interface{}
	if err := json.Unmarshal([]byte(`{
		"messages":[
			{"role":"assistant","content":[
				{"type":"tool_use","id":"read_A","name":"Read","input":{"file_path":"a.png"}},
				{"type":"tool_use","id":"read_B","name":"Read","input":{"file_path":"b.png"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"read_B","content":[
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"REVG"}},
					{"type":"text","text":"ok"},
					{"type":"image_url","image_url":{"url":"https://example.com/b2.png"}}
				]},
				{"type":"tool_result","tool_use_id":"read_A","content":[
					{"type":"text","text":"ok"},
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}
				]},
				{"type":"text","text":"Compare the tool results."}
			]}
		]
	}`), &req); err != nil {
		t.Fatal(err)
	}

	out := anthropicToOpenAIRequest(req, "m")
	msgs := out["messages"].([]interface{})
	if len(msgs) != 4 {
		t.Fatalf("expected assistant + 2 tool + user messages, got %s", mustJSON(t, msgs))
	}
	for i, id := range []string{"read_B", "read_A"} {
		tool := msgs[i+1].(map[string]interface{})
		if tool["role"] != "tool" || tool["tool_call_id"] != id || tool["content"] != "ok" {
			t.Fatalf("expected text-only tool message for %s, got %s", id, mustJSON(t, tool))
		}
	}

	user := msgs[3].(map[string]interface{})
	parts, ok := user["content"].([]interface{})
	if user["role"] != "user" || !ok || len(parts) != 6 {
		t.Fatalf("expected user text and two labeled image groups, got %s", mustJSON(t, user))
	}
	if part := parts[0].(map[string]interface{}); part["type"] != "text" || part["text"] != "Compare the tool results." {
		t.Fatalf("expected the original user text first, got %s", mustJSON(t, part))
	}
	for index, id := range map[int]string{1: "read_B", 4: "read_A"} {
		part := parts[index].(map[string]interface{})
		label, _ := part["text"].(string)
		if part["type"] != "text" || !strings.Contains(label, `tool_call_id="`+id+`"`) {
			t.Errorf("expected the image group for %s at part %d, got %s", id, index, mustJSON(t, part))
		}
	}
	for index, url := range map[int]string{
		2: "data:image/png;base64,REVG",
		3: "https://example.com/b2.png",
		5: "data:image/png;base64,QUJD",
	} {
		part := parts[index].(map[string]interface{})
		image, _ := part["image_url"].(map[string]interface{})
		if part["type"] != "image_url" || image["url"] != url {
			t.Errorf("expected image %s at part %d, got %s", url, index, mustJSON(t, part))
		}
	}
}

// mustJSON renders v as JSON, failing the test on error.
func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	return b
}

// A non-streaming OpenAI completion must translate into an Anthropic message:
// content → content[] text block, usage and stop_reason mapped.
func TestOpenAIResponseToAnthropicText(t *testing.T) {
	body := `{"id":"chatcmpl-1","model":"glm-5.3-flash","choices":[{"index":0,"message":{"role":"assistant","content":"你好，我是 flash"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6}}`
	out, err := openAIResponseToAnthropic([]byte(body))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var msg map[string]interface{}
	if err := json.Unmarshal(out, &msg); err != nil {
		t.Fatalf("output must be valid JSON: %v", err)
	}
	if msg["type"] != "message" || msg["role"] != "assistant" || msg["model"] != "glm-5.3-flash" {
		t.Fatalf("envelope fields wrong: %+v", msg)
	}
	if msg["stop_reason"] != "end_turn" {
		t.Fatalf("stop must map to end_turn, got %v", msg["stop_reason"])
	}
	content := msg["content"].([]interface{})
	if len(content) != 1 {
		t.Fatalf("expected 1 content block, got %d: %v", len(content), content)
	}
	blk := content[0].(map[string]interface{})
	if blk["type"] != "text" || blk["text"] != "你好，我是 flash" {
		t.Fatalf("text block wrong: %+v", blk)
	}
	usage := msg["usage"].(map[string]interface{})
	if usage["input_tokens"] != float64(12) || usage["output_tokens"] != float64(6) {
		t.Fatalf("usage must map prompt/completion tokens, got %+v", usage)
	}
}

// OpenAI tool_calls must become Anthropic tool_use content blocks with parsed
// input, and finish_reason=tool_calls must map to stop_reason=tool_use.
func TestOpenAIResponseToAnthropicToolUse(t *testing.T) {
	body := `{"id":"chatcmpl-2","model":"glm-5.3-flash","choices":[{"index":0,"message":{"role":"assistant","content":"我来运行","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":9}}`
	out, err := openAIResponseToAnthropic([]byte(body))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var msg map[string]interface{}
	json.Unmarshal(out, &msg)
	if msg["stop_reason"] != "tool_use" {
		t.Fatalf("tool_calls must map to stop_reason tool_use, got %v", msg["stop_reason"])
	}
	content := msg["content"].([]interface{})
	if len(content) != 2 {
		t.Fatalf("expected text + tool_use blocks, got %d: %v", len(content), content)
	}
	var tu map[string]interface{}
	for _, b := range content {
		if b.(map[string]interface{})["type"] == "tool_use" {
			tu = b.(map[string]interface{})
		}
	}
	if tu == nil {
		t.Fatal("tool_use block missing")
	}
	if tu["id"] != "call_1" || tu["name"] != "bash" {
		t.Fatalf("tool_use must carry id and name, got %+v", tu)
	}
	input, ok := tu["input"].(map[string]interface{})
	if !ok || input["command"] != "ls" {
		t.Fatalf("arguments JSON string must be parsed into an input object, got %+v", tu["input"])
	}
}

// An upstream error body must be translated into the Anthropic error envelope
// with the HTTP status semantics preserved.
func TestOpenAIErrorTranslated(t *testing.T) {
	errJSON := translateOpenAIError(400, []byte(`{"error":{"message":"model not found","type":"invalid_request_error","code":"invalid_api_key"}}`))
	var e map[string]interface{}
	if err := json.Unmarshal(errJSON, &e); err != nil {
		t.Fatalf("error body must be JSON: %v", err)
	}
	if e["type"] != "error" {
		t.Fatalf("envelope type must be error, got %+v", e)
	}
	ee := e["error"].(map[string]interface{})
	if ee["type"] != "invalid_request_error" || ee["message"] != "model not found" {
		t.Fatalf("error fields wrong: %+v", ee)
	}

	rate := translateOpenAIError(429, []byte(`{"error":{"message":"rate limited"}}`))
	var r map[string]interface{}
	json.Unmarshal(rate, &r)
	re := r["error"].(map[string]interface{})
	if re["type"] != "rate_limit_error" {
		t.Fatalf("429 must map to rate_limit_error, got %v", re["type"])
	}

	svc := translateOpenAIError(502, []byte("bad gateway"))
	var s map[string]interface{}
	json.Unmarshal(svc, &s)
	se := s["error"].(map[string]interface{})
	if se["type"] != "api_error" || se["message"] == "" {
		t.Fatalf("5xx must map to api_error with a message, got %+v", se)
	}
}

const openAITextChunks = `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"你"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"好"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]
`

// An OpenAI streaming chunk sequence must become a full Anthropic event stream:
// message_start → content_block_start → text deltas → message_delta → message_stop.
func TestTranslateOpenAIStreamText(t *testing.T) {
	var buf strings.Builder
	translateOpenAIStream(strings.NewReader(openAITextChunks), &buf, "glm-5.3-flash")

	out := buf.String()
	// Every data: line in the output must belong to an event block (preceded by
	// an event: line) — raw OpenAI chunk lines would leak without a label.
	lines := strings.Split(out, "\n")
	for i, ln := range lines {
		if strings.HasPrefix(ln, "data:") {
			if i == 0 || !strings.HasPrefix(lines[i-1], "event:") {
				t.Fatalf("raw OpenAI data line leaked without an event label: %q", ln)
			}
		}
	}
	if p := ssePayloadsAll(out, "message_start"); len(p) != 1 || !strings.Contains(p[0], `"model":"glm-5.3-flash"`) {
		t.Fatalf("message_start must carry the openai model, got %v", p)
	}
	deltas := ssePayloadsAll(out, "content_block_delta")
	if len(deltas) != 2 {
		t.Fatalf("expected 2 text deltas, got %d: %s", len(deltas), out)
	}
	if !strings.Contains(deltas[0], `"你"`) || !strings.Contains(deltas[1], `"好"`) {
		t.Fatalf("text deltas must carry the streamed text, got %v", deltas)
	}
	if p := ssePayloadsAll(out, "message_delta"); len(p) != 1 || !strings.Contains(p[0], `"stop_reason":"end_turn"`) {
		t.Fatalf("message_delta must carry the mapped stop_reason, got %v", p)
	}
	if len(ssePayloadsAll(out, "message_stop")) != 1 {
		t.Fatalf("exactly one message_stop expected")
	}
	// Control-flow order must be preserved.
	order := []string{"message_start", "content_block_start", "content_block_delta", "message_delta", "message_stop"}
	prev := -1
	for _, ev := range order {
		idx := strings.Index(out, "event: "+ev)
		if idx < 0 || idx < prev {
			t.Fatalf("event %q out of order in: %s", ev, out)
		}
		prev = idx
	}
}

const openAIToolChunks = `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"正在调用工具"},"finish_reason":null}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"bash","arguments":""}}]},"finish_reason":null}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"cmd\":\"ls\"}"}}]},"finish_reason":null}]}

data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]
`

// A streaming tool call must surface as an Anthropic tool_use block: block start
// with id/name, input_json_delta deltas, and stop_reason tool_use.
func TestTranslateOpenAIStreamToolCall(t *testing.T) {
	var buf strings.Builder
	translateOpenAIStream(strings.NewReader(openAIToolChunks), &buf, "glm-5.3-flash")

	out := buf.String()
	starts := ssePayloadsAll(out, "content_block_start")
	if len(starts) != 2 {
		t.Fatalf("expected text + tool_use block starts, got %d: %s", len(starts), out)
	}
	var toolStart string
	for _, s := range starts {
		if strings.Contains(s, `"type":"tool_use"`) {
			toolStart = s
		}
	}
	if toolStart == "" {
		t.Fatalf("tool_use block start missing: %s", out)
	}
	if !strings.Contains(toolStart, `"id":"call_9"`) || !strings.Contains(toolStart, `"name":"bash"`) {
		t.Fatalf("tool_use start must carry id and name, got %s", toolStart)
	}
	deltas := ssePayloadsAll(out, "content_block_delta")
	hasJSONDelta := false
	for _, d := range deltas {
		if strings.Contains(d, `"input_json_delta"`) && strings.Contains(d, `"{\"cmd\":\"ls\"}"`) {
			hasJSONDelta = true
		}
	}
	if !hasJSONDelta {
		t.Fatalf("tool arguments must stream as input_json_delta, got %v", deltas)
	}
	if p := ssePayloadsAll(out, "message_delta"); len(p) != 1 || !strings.Contains(p[0], `"stop_reason":"tool_use"`) {
		t.Fatalf("finish_reason must map to stop_reason tool_use, got %v", p)
	}
	if len(ssePayloadsAll(out, "message_stop")) != 1 {
		t.Fatal("exactly one message_stop expected")
	}
}

// A stream that ends without a finish_reason (e.g. only [DONE]) must still close
// every open block and terminate with message_delta + message_stop.
func TestTranslateOpenAIStreamClosesWithoutFinishReason(t *testing.T) {
	chunks := `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}

data: [DONE]
`
	var buf strings.Builder
	translateOpenAIStream(strings.NewReader(chunks), &buf, "glm-5.3-flash")
	out := buf.String()
	if len(ssePayloadsAll(out, "message_delta")) != 1 {
		t.Fatalf("message_delta must be emitted even without finish_reason: %s", out)
	}
	if len(ssePayloadsAll(out, "message_stop")) != 1 {
		t.Fatalf("message_stop must be emitted even without finish_reason: %s", out)
	}
}

// An upstream error chunk inside a stream must surface as an Anthropic error event.
func TestTranslateOpenAIStreamErrorChunk(t *testing.T) {
	chunks := `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}

data: {"error":{"message":"upstream exploded"}}

data: [DONE]
`
	var buf strings.Builder
	translateOpenAIStream(strings.NewReader(chunks), &buf, "glm-5.3-flash")
	out := buf.String()
	if p := ssePayloadsAll(out, "error"); len(p) != 1 || !strings.Contains(p[0], "upstream exploded") {
		t.Fatalf("error chunk must become an error event, got %s", out)
	}
}

// End to end: a request named "flash" hitting the openai route must reach the
// OpenAI upstream in OpenAI format and come back as an Anthropic message.
func TestE2EOpenAIRouteNonStream(t *testing.T) {
	setRoute(t, "flash", "glm-5.3-flash", "")

	var upstreamBody string
	var mu sync.Mutex
	withOpenAIUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		upstreamBody = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"chatcmpl-9","model":"glm-5.3-flash","choices":[{"index":0,"message":{"role":"assistant","content":"你好，我是 flash"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6}}`)
	})

	resp := callHandleMessages(t, `{"model":"flash","max_tokens":100,"system":"你是一位助手","messages":[{"role":"user","content":"你好"}]}`)

	mu.Lock()
	body := upstreamBody
	mu.Unlock()
	var sent map[string]interface{}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("upstream must receive valid JSON: %v", err)
	}
	if sent["model"] != "glm-5.3-flash" {
		t.Fatalf("upstream model must be the openai target, got %v", sent["model"])
	}
	msgs := sent["messages"].([]interface{})
	sys := msgs[0].(map[string]interface{})
	if sys["role"] != "system" || sys["content"] != "你是一位助手" {
		t.Fatalf("upstream request must carry the system message, got %+v", sys)
	}
	if strings.Contains(body, `"/v1/messages"`) || strings.Contains(body, `"anthropic-version"`) {
		t.Fatalf("request must be OpenAI format, got: %s", body)
	}

	var msg map[string]interface{}
	if err := json.Unmarshal([]byte(resp), &msg); err != nil {
		t.Fatalf("client must receive valid JSON: %v\nresp=%s", err, resp)
	}
	if msg["type"] != "message" {
		t.Fatalf("client must receive an anthropic message, got %+v", msg)
	}
	content := msg["content"].([]interface{})
	blk := content[0].(map[string]interface{})
	if blk["text"] != "你好，我是 flash" {
		t.Fatalf("translated reply text wrong: %+v", content)
	}
}

// End to end: streaming through the openai route must surface as Anthropic SSE
// events that Claude Code can consume.
func TestE2EOpenAIRouteStreaming(t *testing.T) {
	setRoute(t, "flash", "glm-5.3-flash", "")

	withOpenAIUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		for _, ln := range []string{
			`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"你"},"finish_reason":null}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"好"},"finish_reason":null}]}`,
			`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		} {
			io.WriteString(w, ln+"\n\n")
			f.Flush()
		}
	})

	resp := callHandleMessages(t, `{"model":"flash","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"你好"}]}`)

	if !strings.Contains(resp, "event: message_start") {
		t.Fatalf("stream must open with message_start, got: %s", resp)
	}
	if p := ssePayloadsAll(resp, "content_block_delta"); len(p) != 2 || !strings.Contains(p[0], "你") {
		t.Fatalf("text deltas missing from the stream, got: %s", resp)
	}
	if len(ssePayloadsAll(resp, "message_stop")) != 1 {
		t.Fatalf("stream must end with exactly one message_stop, got: %s", resp)
	}
}

// End to end: an upstream 400 must pass through as an Anthropic error with the
// same status, not get mangled into a success.
func TestE2EOpenAIErrorPassthrough(t *testing.T) {
	setRoute(t, "flash", "glm-5.3-flash", "")

	withOpenAIUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"model not found","type":"invalid_request_error"}}`)
	})

	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"flash","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`))
	w := httptest.NewRecorder()
	handleMessages(w, req)
	res := w.Result()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 400 {
		t.Fatalf("upstream 400 must stay 400, got %d", res.StatusCode)
	}
	var e map[string]interface{}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("error body must be JSON: %v, got %s", err, body)
	}
	ee := e["error"].(map[string]interface{})
	if ee["type"] != "invalid_request_error" || ee["message"] != "model not found" {
		t.Fatalf("error envelope wrong: %+v", ee)
	}
}

// The sonnet route must keep using the Anthropic gateway untouched (regression):
// the openai branch only fires for routes marked upstream=openai.
func TestSonnetRouteStillUsesAnthropicGateway(t *testing.T) {
	setRoute(t, "flash", "glm-5.3-flash", "")
	setRoute(t, "sonnet", "DeepSeek-V4-Flash-0731", "")

	got := modelSentToUpstream(t, `{"model":"sonnet","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if got != "DeepSeek-V4-Flash-0731" {
		t.Fatalf("sonnet must still route through the anthropic gateway, upstream received %q", got)
	}
}

// Regression (MYS-915): an image-carrying request whose route targets the OpenAI
// gateway must first have its images VLM-described, then the now-text-only body
// translated to OpenAI and sent to the text model. Before the fix the openai
// branch returned early and skipped the describe pass, so the raw image was
// translated to an image_url that text models reject with 400
// "model ... do not support image params".
func TestOpenAIRouteImageRequestVLMDescribed(t *testing.T) {
	resetImageDescCacheForTests()
	withVLM(t, "MiniMax-M3", 8000)
	setRoute(t, "flash", "DeepSeek-V4-Flash-0731", "openai")
	t.Cleanup(func() {
		withVLM(t, "", 8000)
	})

	var describeCalls int
	var openAIBody string
	var anthropicBody string
	var mu sync.Mutex
	// The VLM describe call goes to the configured anthropic upstream; the
	// translated text-only request goes to the openai upstream.
	anthropicUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		if json.Unmarshal(b, &m) != nil {
			return
		}
		mu.Lock()
		model, _ := m["model"].(string)
		mu.Unlock()
		if model == "MiniMax-M3" {
			mu.Lock()
			describeCalls++
			anthropicBody = string(b)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"这是 VLM 对图片的描述。"}],"model":"MiniMax-M3","id":"vlm-1","usage":{"input_tokens":5,"output_tokens":5}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, nonStreamJSONBody)
	}))
	t.Cleanup(anthropicUp.Close)
	withSchemeAnthropic(t, anthropicUp.URL)

	openAIUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		openAIBody = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"c1","model":"DeepSeek-V4-Flash-0731","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(openAIUp.Close)
	withSchemeChat(t, openAIUp.URL)

	reqBody := `{"model":"flash","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	resp := callHandleMessages(t, reqBody)

	if strings.Contains(resp, "API Error") || strings.Contains(resp, "do not support image") {
		t.Fatalf("image-carrying openai-route request must not surface a text-model image error, got: %s", resp)
	}
	mu.Lock()
	defer mu.Unlock()
	if describeCalls != 1 {
		t.Fatalf("expected exactly 1 VLM describe call, got %d", describeCalls)
	}
	if !strings.Contains(anthropicBody, `"type":"image"`) {
		t.Fatalf("the VLM describe request must carry the raw image block, got: %s", anthropicBody)
	}
	var sent map[string]interface{}
	if err := json.Unmarshal([]byte(openAIBody), &sent); err != nil {
		t.Fatalf("openai upstream must receive valid JSON: %v", err)
	}
	if sent["model"] != "DeepSeek-V4-Flash-0731" {
		t.Fatalf("the translated request must target the openai text model, got %v", sent["model"])
	}
	if !strings.Contains(openAIBody, "这里有一个 image") {
		t.Fatalf("the translated openai request must carry the VLM description in place of the image, got: %s", openAIBody)
	}
	if strings.Contains(openAIBody, "image_url") || strings.Contains(openAIBody, `"type":"image"`) {
		t.Fatalf("the translated openai request must not carry the raw image, got: %s", openAIBody)
	}
}

// Regression (MYS-915): when the VLM describe pass fails on an openai-route image
// request, the request must fall back to the VLM model (via the anthropic
// gateway) so the image is still handled — mirroring the anthropic-route
// fallback. Before the fix the openai branch skipped the describe pass entirely,
// so an image-carrying request went straight to the text model and failed.
func TestOpenAIRouteImageDescribeFailFallsBackToVLM(t *testing.T) {
	resetImageDescCacheForTests()
	withVLM(t, "MiniMax-M3", 8000)
	setRoute(t, "flash", "DeepSeek-V4-Flash-0731", "openai")
	t.Cleanup(func() {
		withVLM(t, "", 8000)
	})

	var anthropicCalls int
	var openAICalls int
	var mu sync.Mutex
	// The VLM describe call (model == MiniMax-M3) fails; the fallback then sends
	// the original image-carrying request to the VLM model, which succeeds.
	anthropicUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		if json.Unmarshal(b, &m) != nil {
			return
		}
		mu.Lock()
		anthropicCalls++
		model, _ := m["model"].(string)
		mu.Unlock()
		if model == "MiniMax-M3" {
			// First call is the describe pass (fail it), the second is the
			// VLM fallback (succeed).
			mu.Lock()
			n := anthropicCalls
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(500)
				io.WriteString(w, `{"error":{"message":"vlm down"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"vlm fallback ok"}],"model":"MiniMax-M3","id":"vlm-2","usage":{"input_tokens":5,"output_tokens":5}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, nonStreamJSONBody)
	}))
	t.Cleanup(anthropicUp.Close)
	withSchemeAnthropic(t, anthropicUp.URL)

	openAIUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		openAICalls++
		mu.Unlock()
		w.WriteHeader(500)
	}))
	t.Cleanup(openAIUp.Close)
	withSchemeChat(t, openAIUp.URL)

	reqBody := `{"model":"flash","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	resp := callHandleMessages(t, reqBody)

	mu.Lock()
	defer mu.Unlock()
	if anthropicCalls != 2 {
		t.Fatalf("expected 2 anthropic calls (describe fail + VLM fallback), got %d", anthropicCalls)
	}
	if openAICalls != 0 {
		t.Fatalf("describe failure must not forward to the openai gateway, got %d openai calls", openAICalls)
	}
	if !strings.Contains(resp, "vlm fallback ok") {
		t.Fatalf("expected the VLM fallback reply, got: %q", resp)
	}
}

// ---- MYS-940: supports_image 与 default_upstream ----

// setRouteFull pins a routing entry including the supports_image flag.
func setRouteFull(t *testing.T, alias, model, upstream string, supportsImage bool) {
	t.Helper()
	s := ensureScheme(t)
	if s.Routes == nil {
		s.Routes = map[string]RouteEntry{}
	}
	if s.DeclaredRoutes == nil {
		s.DeclaredRoutes = map[string]bool{}
	}
	s.Routes[alias] = RouteEntry{Model: model, SupportsImage: supportsImage}
	s.DeclaredRoutes[alias] = true
}

// [routing] table values must carry an optional supports_image flag. A route with
// supports_image=true declares that the upstream model already understands images,
// so the proxy must NOT run its builtin VLM describe pass for that model.
func TestLoadConfigParsesSupportsImageFlag(t *testing.T) {
	withTempConfig(t, testMainTOML, `protocol = "anthropic"
url = "https://anthropic.example/api"
key = "sk"

[routing]
sonnet = { model = "DeepSeek-V4-Flash-0731", supports_image = true }
opus = { model = "GLM-5.2", supports_image = false }
haiku = { model = "glm-5.3-flash", supports_image = true }
`)

	s := currentScheme()
	if tr := s.Routes["sonnet"]; !tr.SupportsImage {
		t.Fatalf("sonnet must decode supports_image=true, got %+v", tr)
	}
	if tr := s.Routes["opus"]; tr.SupportsImage {
		t.Fatalf("opus must decode supports_image=false, got %+v", tr)
	}
	if tr := s.Routes["haiku"]; !tr.SupportsImage {
		t.Fatalf("haiku must keep its own supports_image rather than inherit sonnet's, got %+v", tr)
	}
}

// A route with supports_image=true must forward image-carrying requests straight
// to the target model with the image block intact — the builtin VLM describe pass
// is skipped entirely.
func TestImageRequestSkipsVLMWhenRouteSupportsImage(t *testing.T) {
	resetImageDescCacheForTests()
	withVLM(t, "MiniMax-M3", 8000)
	setRouteFull(t, "vision", "GLM-5.3", "", true)
	t.Cleanup(func() {
		withVLM(t, "", 8000)
	})

	var vlmCalls int
	var forwarded string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		if json.Unmarshal(b, &m) != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		model, _ := m["model"].(string)
		if model == "MiniMax-M3" {
			vlmCalls++
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"vlm"}],"model":"MiniMax-M3","id":"vlm","usage":{"input_tokens":1,"output_tokens":1}}`)
			return
		}
		forwarded = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, nonStreamJSONBody)
	}))
	t.Cleanup(upstream.Close)
	withAnthropicUpstream(t, upstream.URL)

	reqBody := `{"model":"vision","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	callHandleMessages(t, reqBody)

	mu.Lock()
	defer mu.Unlock()
	if vlmCalls != 0 {
		t.Fatalf("supports_image=true route must skip the VLM describe pass, got %d VLM calls", vlmCalls)
	}
	if !strings.Contains(forwarded, `"type":"image"`) {
		t.Fatalf("image block must be forwarded intact to the text model, got: %s", forwarded)
	}
	if !strings.Contains(forwarded, `"model":"GLM-5.3"`) {
		t.Fatalf("supports_image=true request must reach the target model, got: %s", forwarded)
	}
}

// supports_image=true on an openai-route model: the image is translated to an
// image_url payload (no VLM pass), so the openai text model receives it directly.
func TestImageRequestSkipsVLMWhenSupportsImageOpenAIRoute(t *testing.T) {
	resetImageDescCacheForTests()
	withVLM(t, "MiniMax-M3", 8000)
	setRouteFull(t, "vision", "glm-5.3-flash", "openai", true)
	t.Cleanup(func() {
		withVLM(t, "", 8000)
	})

	// The describe pass keeps an anthropic upstream; the text route is openai. A
	// supports_image route must never touch the anthropic one.
	switchAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"unexpected anthropic call"}],"model":"x","id":"x","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(switchAnthropic.Close)
	withSchemeAnthropic(t, switchAnthropic.URL)

	var openAIBody string
	openAIUp := withOpenAIUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		openAIBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"c1","model":"glm-5.3-flash","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
	t.Cleanup(openAIUp.Close)

	reqBody := `{"model":"vision","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	resp := callHandleMessages(t, reqBody)

	if !strings.Contains(resp, `"ok"`) {
		t.Fatalf("openai reply must pass through, got: %q", resp)
	}
	if !strings.Contains(openAIBody, `"image_url"`) {
		t.Fatalf("image must be translated to image_url for the openai gateway, got: %s", openAIBody)
	}
	if strings.Contains(openAIBody, `"type":"image"`) {
		t.Fatalf("anthropic image block must not leak into the openai body, got: %s", openAIBody)
	}
}

// A supports_image=true route whose model still returns 400 "do not support image"
// must pass the error through rather than retry with the VLM — the operator declared
// the model image-capable, so a rejection is a config error worth surfacing.
func TestSupportsImageImage400PassesThroughNoRetry(t *testing.T) {
	resetImageDescCacheForTests()
	withVLM(t, "MiniMax-M3", 8000)
	setRouteFull(t, "vision", "GLM-5.3", "", true)
	t.Cleanup(func() {
		withVLM(t, "", 8000)
	})

	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"Model do not support image input"}}`)
	}))
	t.Cleanup(upstream.Close)
	withAnthropicUpstream(t, upstream.URL)

	reqBody := `{"model":"vision","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	resp := callHandleMessages(t, reqBody)
	if calls != 1 {
		t.Fatalf("supports_image=true 400 must not retry to the VLM, got %d upstream calls", calls)
	}
	if !strings.Contains(resp, "do not support image") {
		t.Fatalf("the 400 must pass through unchanged, got: %q", resp)
	}
}



// ---------------------------------------------------------------------------
// Effort / reasoning pass-through on the OpenAI gateway.
//
// Claude Code talks to this proxy over the Anthropic Messages API and expresses
// its effort tier as `output_config.effort`. The OpenAI gateway has a first-class
// parameter for exactly that (`reasoning_effort`), so the translation must carry
// the tier across instead of dropping it — otherwise every Claude Code effort
// setting collapses onto the same upstream request and the tiers are untestable.
// ---------------------------------------------------------------------------

// upstreamReasoningEfforts is the closed set the deployment's upstream accepts;
// it rejects `max` with an invalid_params 400, so the mapping must clamp to it.
var upstreamReasoningEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh"}

func translateWithEffort(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	var req map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	return anthropicToOpenAIRequest(req, "DeepSeek-V3.2")
}

// Every effort spelling the upstream accepts must survive translation verbatim.
func TestAnthropicToOpenAIRequestKeepsAcceptedEffort(t *testing.T) {
	for _, effort := range upstreamReasoningEfforts {
		out := translateWithEffort(t, `{
			"model":"sonnet","max_tokens":16,
			"output_config":{"effort":"`+effort+`"},
			"messages":[{"role":"user","content":"hi"}]
		}`)
		if got := out["reasoning_effort"]; got != effort {
			t.Fatalf("output_config.effort=%q must map to reasoning_effort=%q, got %v",
				effort, effort, got)
		}
	}
}

// `max` is Claude Code's highest tier but the upstream rejects the wire value
// `max` with a 400, so it clamps to the highest value the upstream does accept.
func TestAnthropicToOpenAIRequestClampsMaxEffort(t *testing.T) {
	out := translateWithEffort(t, `{
		"model":"sonnet","max_tokens":16,
		"output_config":{"effort":"max"},
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if got := out["reasoning_effort"]; got != "xhigh" {
		t.Fatalf("effort=max must clamp to xhigh (the highest accepted), got %v", got)
	}
}

// An unknown or absent effort must not invent a value: the upstream applies its
// own default, and fabricating a tier would silently change every plain request.
func TestAnthropicToOpenAIRequestOmitsEffortWhenAbsent(t *testing.T) {
	for name, raw := range map[string]string{
		"no output_config": `{"model":"sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		"empty effort":     `{"model":"sonnet","max_tokens":16,"output_config":{"effort":""},"messages":[{"role":"user","content":"hi"}]}`,
		"unknown effort":   `{"model":"sonnet","max_tokens":16,"output_config":{"effort":"turbo"},"messages":[{"role":"user","content":"hi"}]}`,
	} {
		out := translateWithEffort(t, raw)
		if _, has := out["reasoning_effort"]; has {
			t.Fatalf("%s: must not send reasoning_effort, got %v", name, out["reasoning_effort"])
		}
	}
}

// Claude Code sends `thinking:{type:"adaptive"}`, which this upstream rejects
// ("'type' must be in [enabled, disabled, auto]"). It must never reach upstream
// raw; the effort tier above is what carries the setting across.
func TestAnthropicToOpenAIRequestDropsAdaptiveThinking(t *testing.T) {
	out := translateWithEffort(t, `{
		"model":"sonnet","max_tokens":16,
		"thinking":{"type":"adaptive","display":"omitted"},
		"output_config":{"effort":"xhigh"},
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if _, has := out["thinking"]; has {
		t.Fatalf("adaptive thinking is rejected by the upstream and must be dropped, got %v", out["thinking"])
	}
	if out["reasoning_effort"] != "xhigh" {
		t.Fatalf("the effort tier must still cross over, got %v", out["reasoning_effort"])
	}
}

// The thinking block is never forwarded, whatever shape it takes: the OpenAI
// gateway has no equivalent field, and Claude Code's `adaptive` form is one the
// upstream actively rejects. The effort tier travels separately as
// reasoning_effort, so dropping this costs no reasoning control.
func TestAnthropicToOpenAIRequestDropsThinking(t *testing.T) {
	for _, raw := range []string{
		`{"model":"sonnet","max_tokens":1024,"thinking":{"type":"enabled","budget_tokens":8000},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"sonnet","max_tokens":1024,"thinking":{"type":"adaptive","display":"omitted"},"messages":[{"role":"user","content":"hi"}]}`,
	} {
		out := translateWithEffort(t, raw)
		if v, has := out["thinking"]; has {
			t.Fatalf("thinking must not be forwarded to the OpenAI gateway, got %v", v)
		}
	}
}

// When the describe pass fails on an openai-served VLM, the whole request has to be
// routed to that VLM — which means translating it to chat-completions, not sending
// the Anthropic body to an openai endpoint. The fallback used to assume the VLM
// upstream spoke anthropic.
func TestOpenAIVLMDescribeFailFallsBackThroughTranslation(t *testing.T) {
	resetImageDescCacheForTests()
	t.Cleanup(resetImageDescCacheForTests)

	var mu sync.Mutex
	var fallbackBody string
	calls := 0

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		json.Unmarshal(b, &m)
		model, _ := m["model"].(string)

		mu.Lock()
		calls++
		n := calls
		if model == "vision-model" && n == 1 {
			// First describe attempt fails; the fallback then goes to the same model.
			mu.Unlock()
			w.WriteHeader(500)
			return
		}
		if model == "vision-model" {
			fallbackBody = string(b)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"c1","model":"vision-model","choices":[{"index":0,"message":{"role":"assistant","content":"vlm saw it"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	}))
	t.Cleanup(upstream.Close)

	withSchemeChat(t, upstream.URL)
	withVLM(t, "vision-model", 8000)
	setRoute(t, "sonnet", "text-model", "")

	resp := callHandleMessages(t, `{"model":"sonnet","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`)

	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("expected describe (fail) then fallback, got %d calls", calls)
	}
	// The fallback must be a chat-completions body: role/content parts, and the image
	// as an image_url rather than an Anthropic image block.
	if !strings.Contains(fallbackBody, `"role":"user"`) {
		t.Fatalf("the fallback must be translated to a chat request, got: %s", fallbackBody)
	}
	if !strings.Contains(fallbackBody, `"image_url"`) {
		t.Fatalf("the fallback must carry the image as image_url, got: %s", fallbackBody)
	}
	if strings.Contains(fallbackBody, `"type":"image"`) {
		t.Fatalf("the fallback must not send an Anthropic image block, got: %s", fallbackBody)
	}
	if !strings.Contains(resp, "vlm saw it") {
		t.Fatalf("the client must receive the VLM reply, got: %q", resp)
	}
}
