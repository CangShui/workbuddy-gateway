package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRepairReasoningHistoryPreservesCopiesAndMarksMissing(t *testing.T) {
	obj := map[string]any{
		"model":            "DeepSeek-v4.1-flash",
		"reasoning_effort": "high",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": "a", "reasoning_content": "original"},
			map[string]any{"role": "assistant", "content": "b", "reasoning": "legacy"},
			map[string]any{"role": "assistant", "content": "c"},
			map[string]any{"role": "assistant", "content": "d", "reasoning_content": nil},
			map[string]any{"role": "tool", "content": "result"},
		},
	}
	report := repairReasoningHistory(obj)
	if !report.Applied || !report.ThinkingEnabled || !report.HasTrace || report.AssistantMessages != 4 ||
		report.PreservedContent != 1 || report.CopiedFromReasoning != 1 || report.EmptyContentAdded != 2 ||
		report.InvalidContentReplaced != 1 || report.ReasoningMirrored != 1 || report.ReasoningPlaceholders != 2 {
		t.Fatalf("unexpected repair report: %+v", report)
	}
	msgs := obj["messages"].([]any)
	want := [][2]string{{"original", "original"}, {"legacy", "legacy"}, {"", " "}, {"", " "}}
	for i, pair := range want {
		msg := msgs[i+1].(map[string]any)
		if msg["reasoning_content"] != pair[0] || msg["reasoning"] != pair[1] {
			t.Fatalf("assistant[%d] = %#v, want rc=%q reasoning=%q", i, msg, pair[0], pair[1])
		}
	}
	if _, exists := msgs[0].(map[string]any)["reasoning_content"]; exists {
		t.Fatal("user message unexpectedly modified")
	}
	if _, exists := msgs[len(msgs)-1].(map[string]any)["reasoning"]; exists {
		t.Fatal("tool result unexpectedly modified")
	}
	// 相同输入重复经过共享出站管线，不应改变任何已补过的字段。
	before := make([]map[string]any, 4)
	for i := range before {
		msg := msgs[i+1].(map[string]any)
		before[i] = map[string]any{"reasoning_content": msg["reasoning_content"], "reasoning": msg["reasoning"]}
	}
	repairReasoningHistory(obj)
	for i := range before {
		msg := msgs[i+1].(map[string]any)
		if msg["reasoning_content"] != before[i]["reasoning_content"] || msg["reasoning"] != before[i]["reasoning"] {
			t.Fatalf("repeat changed assistant[%d]: %#v", i, msg)
		}
	}
}

func TestRepairReasoningHistoryThinkingGate(t *testing.T) {
	cases := []struct {
		name  string
		body  map[string]any
		apply bool
	}{
		{"non-deepseek untouched", map[string]any{"model": "hy4-preview", "reasoning_effort": "high", "messages": []any{map[string]any{"role": "assistant", "content": "ok"}}}, false},
		{"deepseek without explicit thinking or trace untouched", map[string]any{"model": "deepseek-v4.1-flash", "messages": []any{map[string]any{"role": "assistant", "content": "ok"}}}, false},
		{"disabled without trace untouched", map[string]any{"model": "deepseek-v4.1-flash", "thinking": map[string]any{"type": "disabled"}, "reasoning_effort": "high", "messages": []any{map[string]any{"role": "assistant", "content": "ok"}}}, false},
		{"disabled with trace still replays history", map[string]any{"model": "deepseek-v4.1-flash", "thinking": map[string]any{"type": "disabled"}, "messages": []any{map[string]any{"role": "assistant", "reasoning": "earlier", "content": "ok"}, map[string]any{"role": "assistant", "content": "more"}}}, true},
		{"nested reasoning effort enables replay", map[string]any{"model": "deepseek-v4.1-flash", "reasoning": map[string]any{"effort": "high"}, "messages": []any{map[string]any{"role": "assistant", "content": "ok"}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := repairReasoningHistory(tc.body)
			if report.Applied != tc.apply {
				t.Fatalf("report=%+v want apply=%t", report, tc.apply)
			}
			msgs := tc.body["messages"].([]any)
			for _, raw := range msgs {
				msg := raw.(map[string]any)
				if !tc.apply {
					if _, exists := msg["reasoning_content"]; exists {
						t.Fatalf("skipped request was modified: %#v", msg)
					}
					continue
				}
				if _, ok := msg["reasoning_content"].(string); !ok {
					t.Fatalf("assistant missing string reasoning_content: %#v", msg)
				}
				if reasoning, ok := msg["reasoning"].(string); !ok || reasoning == "" {
					t.Fatalf("assistant missing nonempty reasoning marker: %#v", msg)
				}
			}
		})
	}
}

func TestRepairReasoningHistoryMinimaxM4(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fields   map[string]any
		want     map[string]any
		mirrored int
		removed  int
	}{
		{"迁移历史", map[string]any{"reasoning_content": "  history  "}, map[string]any{"reasoning": "  history  "}, 1, 1},
		{"填补空字段", map[string]any{"reasoning_content": "history", "reasoning": ""}, map[string]any{"reasoning": "history"}, 1, 1},
		{"去除完全相同的副本", map[string]any{"reasoning": "history", "reasoning_content": "history"}, map[string]any{"reasoning": "history"}, 0, 1},
		{"保留两个不同的值", map[string]any{"reasoning": "full", "reasoning_content": "partial"}, map[string]any{"reasoning": "full", "reasoning_content": "partial"}, 0, 0},
		{"已有上游字段", map[string]any{"reasoning": "history"}, map[string]any{"reasoning": "history"}, 0, 0},
		{"没有历史不加占位", map[string]any{}, map[string]any{}, 0, 0},
		{"空历史不加占位", map[string]any{"reasoning_content": ""}, map[string]any{"reasoning_content": ""}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.fields["role"], tc.want["role"] = "assistant", "assistant"
			tool := map[string]any{"role": "tool", "reasoning_content": "not assistant reasoning"}
			obj := map[string]any{"model": " MiniMax-M4 ", "reasoning_effort": "max",
				"thinking": map[string]any{"type": "disabled"}, "messages": []any{tc.fields, tool}}
			got := repairReasoningHistory(obj)
			if got.ReasoningMirrored != tc.mirrored || got.RedundantContentRemoved != tc.removed ||
				got.Applied != (tc.removed > 0) || got.ThinkingEnabled {
				t.Fatalf("report=%+v", got)
			}
			if !reflect.DeepEqual(tc.fields, tc.want) || obj["reasoning_effort"] != "max" ||
				tool["reasoning_content"] != "not assistant reasoning" || tool["reasoning"] != nil {
				t.Fatalf("unexpected request after repair: %#v", obj)
			}
			if repairReasoningHistory(obj).Applied || !reflect.DeepEqual(tc.fields, tc.want) {
				t.Fatalf("replaying the repair altered already normalized history: %#v", obj)
			}
		})
	}
	for _, model := range []string{"minimax-m2", "minimax-m4-preview", "hy4-preview"} {
		msg := map[string]any{"role": "assistant", "reasoning_content": "history for another model"}
		obj := map[string]any{"model": model, "messages": []any{msg}}
		if repairReasoningHistory(obj).Applied || msg["reasoning"] != nil || msg["reasoning_content"] != "history for another model" {
			t.Fatalf("model %s should not use M4 rules: %#v", model, msg)
		}
	}
}

func TestEndpointsForwardMinimaxM4ToolReasoning(t *testing.T) {
	for _, tc := range []struct{ route, body string }{
		{"/v1/chat/completions", `{"model":"minimax-m4","stream":true,"messages":[
			{"role":"system","content":"s"},
			{"role":"user","content":"run"},
			{"role":"assistant","content":"","reasoning_content":"m4-synthetic-private-trace","tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_a","content":"ok"}
		]}`},
		{"/v1/responses", `{"model":"minimax-m4","stream":true,"instructions":"s","input":[
			{"role":"user","content":"run"},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"m4-synthetic-private-trace"}]},
			{"type":"function_call","call_id":"call_a","name":"read","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_a","output":"ok"}
		]}`},
	} {
		t.Run(tc.route, func(t *testing.T) {
			isolatedGatewayConfig(t)
			messages := captureUpstreamMessages(t, tc.route, tc.body)
			if got := rolesOf(map[string]any{"messages": messages}); !reflect.DeepEqual(got, []string{"system", "user", "assistant", "tool"}) {
				t.Fatalf("upstream roles = %v", got)
			}
			first := messages[2].(map[string]any)
			_, duplicate := first["reasoning_content"]
			if first["reasoning"] != "m4-synthetic-private-trace" || duplicate ||
				!reflect.DeepEqual(callIDs(first), []string{"call_a"}) ||
				!reflect.DeepEqual(outputIDs(messages), []string{"call_a"}) {
				t.Fatalf("upstream tool history = %#v", messages)
			}
			files, err := filepath.Glob(filepath.Join(logDir, "gateway-*.log"))
			if err != nil || len(files) != 1 {
				t.Fatalf("expected persisted gateway audit, files=%v err=%v", files, err)
			}
			raw, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			audit := string(raw)
			if !strings.Contains(audit, "[推理历史回填] traceId=") ||
				!strings.Contains(audit, "规则=minimax-m4") ||
				!strings.Contains(audit, "写入reasoning=1") ||
				!strings.Contains(audit, "移除重复reasoning_content=1") ||
				strings.Contains(audit, "m4-synthetic-private-trace") {
				t.Fatal("M4 审计应记录 TraceID 与迁移计数，不应记录推理原文")
			}
		})
	}
}

func TestChatEndpointRepairsDeepSeekReasoningHistory(t *testing.T) {
	body := `{"model":"deepseek-v4.1-flash","stream":true,"reasoning_effort":"high","messages":[
		{"role":"system","content":"s"},
		{"role":"user","content":"run"},
		{"role":"assistant","content":"start","reasoning_content":"real trace","tool_calls":[{"id":"call_a","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_a","content":"ok"},
		{"role":"assistant","content":"next","reasoning":"legacy trace","tool_calls":[{"id":"call_b","type":"function","function":{"name":"grep","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_b","content":"ok"},
		{"role":"assistant","content":"done"}
	]}`
	messages := captureUpstreamMessages(t, "/v1/chat/completions", body)
	if len(messages) != 7 || !reflect.DeepEqual(rolesOf(map[string]any{"messages": messages}), []string{"system", "user", "assistant", "tool", "assistant", "tool", "assistant"}) {
		t.Fatalf("chat history topology changed: %#v", messages)
	}
	first := messages[2].(map[string]any)
	if first["reasoning_content"] != "real trace" || first["reasoning"] != "real trace" {
		t.Fatalf("original Chat reasoning was not preserved and mirrored: %#v", first)
	}
	second := messages[4].(map[string]any)
	if second["reasoning_content"] != "legacy trace" || second["reasoning"] != "legacy trace" {
		t.Fatalf("legacy Chat reasoning was not copied: %#v", second)
	}
	last := messages[6].(map[string]any)
	if last["reasoning_content"] != "" || last["reasoning"] != " " {
		t.Fatalf("missing Chat reasoning fields were not backfilled: %#v", last)
	}
}
