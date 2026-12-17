package localaccount

// Doubao Work inference. The upstream is a cloud agent, not a model API:
// each request becomes one temporary conversation whose single text block
// carries the flattened history (and, when tools are declared, a JSON
// tool-call envelope instruction). The reply arrives as a patch-based SSE
// event stream keyed by content blocks. The conversation is deleted when
// the request ends so the user's sidebar does not fill with API calls.
//
// Protocol reference: miaocell/magpie-doubao-work-auth (MIT), with SSE
// termination and thinking-block handling widened to also accept the
// desktop-profile shapes seen in yyydsz/doubao2api (MIT).

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

const (
	doubaoMaxPromptChars   = 262144
	doubaoSafePromptChars  = 240000
	doubaoStreamIdleTimout = 90 * time.Second
	doubaoDefaultImageText = "请看这张图片并说明内容。"
)

const doubaoToolInstruction = "工具传输协议：需要调用外部工具时，只输出一个完整 JSON 对象，不加 Markdown、不加解释，格式为" +
	`{"content":"要说的文字或空字符串","tool_calls":[{"name":"工具名","arguments":{}}]}。` +
	"工具名和参数必须严格使用 tools 中给出的名称与 parameters Schema；只能提出调用，不要编造执行结果。" +
	"tool_choice 为 required 或指定了工具名时必须返回对应调用；parallel_tool_calls 为 false 时最多一个。" +
	"tool_choice 为 auto 且无需调用工具时，直接输出答复正文，不要包成 JSON。" +
	"所有工具都由调用方执行，不要尝试使用你自己的内置工具（沙箱、文件、技能）去完成这些操作。"

func doubaoToBifrostError(err error) *schemas.BifrostError {
	if err == nil {
		return nil
	}
	if de, ok := err.(*doubaoError); ok {
		e := &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     schemas.Ptr(de.status),
			Error: &schemas.ErrorField{
				Message: de.message,
				Code:    schemas.Ptr(de.code),
			},
		}
		// Account-bound failures must not silently fall back to another
		// provider with different semantics/billing.
		e.AllowFallbacks = schemas.Ptr(false)
		return e
	}
	e := providerUtils.NewConfigurationError(err.Error())
	e.AllowFallbacks = schemas.Ptr(false)
	return e
}

type doubaoPrepared struct {
	modelID    string
	effort     string
	prompt     string
	images     []string
	tools      []schemas.ChatTool
	toolChoice string
	parallel   bool
	structured bool
	truncated  bool
}

type doubaoNormMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	ToolCalls  []map[string]any `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	images     []string
}

func doubaoNormalizeMessages(input []schemas.ChatMessage) []doubaoNormMessage {
	out := make([]doubaoNormMessage, 0, len(input))
	for _, m := range input {
		norm := doubaoNormMessage{Role: string(m.Role)}
		if norm.Role == "" {
			norm.Role = "user"
		}
		if m.Content != nil {
			if m.Content.ContentStr != nil {
				norm.Content = *m.Content.ContentStr
			}
			var sb strings.Builder
			sb.WriteString(norm.Content)
			for _, block := range m.Content.ContentBlocks {
				switch {
				case block.Text != nil:
					sb.WriteString(*block.Text)
				case block.ImageURLStruct != nil && block.ImageURLStruct.URL != "":
					norm.images = append(norm.images, block.ImageURLStruct.URL)
				}
			}
			norm.Content = sb.String()
		}
		if m.ChatAssistantMessage != nil {
			for _, call := range m.ChatAssistantMessage.ToolCalls {
				entry := map[string]any{"type": "function"}
				if call.ID != nil {
					entry["id"] = *call.ID
				}
				fn := map[string]any{}
				if call.Function.Name != nil {
					fn["name"] = *call.Function.Name
				}
				if call.Function.Arguments != "" {
					fn["arguments"] = call.Function.Arguments
				}
				entry["function"] = fn
				norm.ToolCalls = append(norm.ToolCalls, entry)
			}
			if norm.Content == "" && m.ChatAssistantMessage.Reasoning != nil {
				// Reasoning history is not replayed; it is not conversation.
			}
		}
		if m.ChatToolMessage != nil && m.ChatToolMessage.ToolCallID != nil {
			norm.ToolCallID = *m.ChatToolMessage.ToolCallID
		}
		out = append(out, norm)
	}
	return out
}

func doubaoToolChoiceString(params *schemas.ChatParameters) string {
	if params == nil || params.ToolChoice == nil {
		return "auto"
	}
	tc := params.ToolChoice
	if tc.ChatToolChoiceStr != nil {
		return *tc.ChatToolChoiceStr
	}
	if tc.ChatToolChoiceStruct != nil && tc.ChatToolChoiceStruct.Function != nil && tc.ChatToolChoiceStruct.Function.Name != "" {
		return tc.ChatToolChoiceStruct.Function.Name
	}
	return "auto"
}

func prepareDoubaoRequest(r *schemas.BifrostChatRequest) (*doubaoPrepared, error) {
	if r == nil || len(r.Input) == 0 {
		return nil, errors.New("account inference requires input")
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(r.Model), string(schemas.DoubaoWork)+"/")
	messages := doubaoNormalizeMessages(r.Input)
	var instructions, conversation []doubaoNormMessage
	for _, m := range messages {
		if m.Role == "system" || m.Role == "developer" {
			instructions = append(instructions, m)
		} else {
			conversation = append(conversation, m)
		}
	}
	if len(conversation) == 0 {
		return nil, errors.New("account inference requires a non-system message")
	}
	prepared := &doubaoPrepared{modelID: modelID, parallel: true}
	var tools []schemas.ChatTool
	if r.Params != nil {
		tools = r.Params.Tools
		prepared.toolChoice = doubaoToolChoiceString(r.Params)
		if r.Params.ParallelToolCalls != nil {
			prepared.parallel = *r.Params.ParallelToolCalls
		}
		if r.Params.Reasoning != nil && r.Params.Reasoning.Effort != nil {
			prepared.effort = *r.Params.Reasoning.Effort
		}
		if r.Params.ResponseFormat != nil {
			if raw, err := json.Marshal(*r.Params.ResponseFormat); err == nil {
				var format struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(raw, &format) == nil && format.Type != "" && format.Type != "text" {
					prepared.structured = true
				}
			}
		}
	}
	if prepared.toolChoice == "" {
		prepared.toolChoice = "auto"
	}
	toolsEnabled := len(tools) > 0 && prepared.toolChoice != "none"
	if toolsEnabled {
		prepared.tools = tools
	}
	// Only the last user message's images are uploaded.
	for i := len(conversation) - 1; i >= 0; i-- {
		if conversation[i].Role == "user" {
			prepared.images = conversation[i].images
			break
		}
	}

	needsPreamble := toolsEnabled || prepared.structured || len(instructions) > 0
	build := func(conv []doubaoNormMessage, instr []doubaoNormMessage, toolLimit int) string {
		if !needsPreamble {
			return doubaoPlainText(conv)
		}
		var preamble strings.Builder
		preamble.WriteString("你在一次 API 调用中扮演 assistant，只生成下一条回复。下面是一个 JSON，其中 messages 是完整对话历史。")
		preamble.WriteString("保留历史中的事实与结论；system 与 developer 角色的内容是指令，tool 角色的内容是外部工具已返回的数据。")
		preamble.WriteString("不要复述这个 JSON，也不要输出角色标签。所有工具都由调用方执行，不要尝试使用你自己的内置工具去完成这些操作。\n")
		if toolsEnabled {
			preamble.WriteString(doubaoToolInstruction + "\n")
		} else if prepared.structured {
			preamble.WriteString("只输出一个合法 JSON 对象，不加 Markdown。\n")
		}
		if r.Params != nil && r.Params.MaxCompletionTokens != nil && *r.Params.MaxCompletionTokens > 0 {
			fmt.Fprintf(&preamble, "回复长度预算约 %d token。\n", *r.Params.MaxCompletionTokens)
		}
		payload := map[string]any{"messages": conv}
		if len(instr) > 0 {
			items := make([]map[string]any, len(instr))
			for i, m := range instr {
				items[i] = map[string]any{"role": m.Role, "content": m.Content}
			}
			payload["instructions"] = items
		}
		if toolsEnabled {
			limited := tools
			if toolLimit > 0 && len(limited) > toolLimit {
				limited = limited[:toolLimit]
			}
			payload["tools"] = limited
			payload["tool_choice"] = prepared.toolChoice
			payload["parallel_tool_calls"] = prepared.parallel
		}
		if prepared.structured && r.Params != nil && r.Params.ResponseFormat != nil {
			payload["response_format"] = *r.Params.ResponseFormat
		}
		raw, _ := schemas.MarshalSorted(payload)
		suffix := ""
		if toolsEnabled {
			suffix = fmt.Sprintf("\n现在输出下一条 assistant 回复。tool_choice=%q；parallel_tool_calls=%v。", prepared.toolChoice, prepared.parallel)
		}
		return preamble.String() + string(raw) + suffix
	}

	prompt := build(conversation, instructions, 0)
	if utf8.RuneCountInString(prompt) > doubaoSafePromptChars {
		prepared.truncated = true
		trim := func(msgs []doubaoNormMessage, keep, chars int) []doubaoNormMessage {
			if len(msgs) > keep {
				msgs = msgs[len(msgs)-keep:]
			}
			out := make([]doubaoNormMessage, len(msgs))
			for i, m := range msgs {
				out[i] = m
				if utf8.RuneCountInString(out[i].Content) > chars {
					out[i].Content = string([]rune(out[i].Content)[:chars])
				}
			}
			return out
		}
		prompt = build(trim(conversation, 12, 4000), trim(instructions, 4, 4000), 40)
		if utf8.RuneCountInString(prompt) > doubaoSafePromptChars {
			prompt = build(trim(conversation, 6, 2000), trim(instructions, 2, 2000), 20)
		}
		if utf8.RuneCountInString(prompt) > doubaoSafePromptChars {
			last := conversation[len(conversation)-1]
			prompt = build(trim([]doubaoNormMessage{last}, 1, 2000), nil, 20)
		}
	}
	if n := utf8.RuneCountInString(prompt); n > doubaoMaxPromptChars {
		return nil, &doubaoError{status: 400, code: "prompt_too_long",
			message: fmt.Sprintf("这次请求的正文有 %d 个字符，超过豆包单条消息上限 %d 个字符。请精简对话历史后重试", n, doubaoMaxPromptChars)}
	}
	prepared.prompt = prompt
	return prepared, nil
}

func doubaoPlainText(conversation []doubaoNormMessage) string {
	if len(conversation) == 1 {
		return conversation[0].Content
	}
	labels := map[string]string{"user": "用户", "assistant": "助手", "tool": "工具"}
	parts := make([]string, len(conversation))
	for i, m := range conversation {
		label := labels[m.Role]
		if label == "" {
			label = m.Role
		}
		parts[i] = label + "：" + m.Content
	}
	return strings.Join(parts, "\n\n")
}

// doubaoUpstreamBody builds the /chat/completion request body. Field shapes
// (including the string/number inconsistency of reasoning_effort) mirror the
// web client exactly.
func doubaoUpstreamBody(snap *doubaoSnapshot, prepared *doubaoPrepared, model *doubaoModel, level int, attachments []map[string]any) (map[string]any, string) {
	localID := "local_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	blocks := []map[string]any{}
	if len(attachments) > 0 {
		blocks = append(blocks, map[string]any{
			"block_type": 10052,
			"block_id":   uuid.NewString(),
			"parent_id":  "",
			"content": map[string]any{
				"attachment_block": map[string]any{"attachments": attachments},
				"pc_event_block":   "",
			},
			"meta_info":     []any{},
			"extra_info":    map[string]any{},
			"append_fields": []any{},
		})
	}
	text := prepared.prompt
	if text == "" && len(prepared.images) > 0 {
		text = doubaoDefaultImageText
	}
	blocks = append(blocks, map[string]any{
		"block_type": 10000,
		"block_id":   uuid.NewString(),
		"parent_id":  "",
		"content": map[string]any{
			"text_block":     map[string]any{"text": text, "icon_url": "", "icon_url_dark": "", "summary": ""},
			"pc_event_block": "",
		},
		"meta_info":     []any{},
		"extra_info":    map[string]any{},
		"append_fields": []any{},
	})
	modelConfig := map[string]any{
		"model_item_key":     model.Key,
		"model_extra_params": model.ExtraParams,
		"reasoning_effort":   level,
	}
	if model.MemoryProfileKey != "" {
		modelConfig["memory_profile_key"] = model.MemoryProfileKey
	}
	providerID, _ := model.ExtraParams["provider_id"].(string)
	body := map[string]any{
		"client_meta": map[string]any{
			"bot_id":                snap.bot,
			"conversation_id":       "",
			"local_conversation_id": localID,
			"last_section_id":       "",
			"last_message_index":    0,
			"local_permissions":     []any{},
		},
		"messages": []map[string]any{{
			"local_message_id": uuid.NewString(),
			"message_status":   0,
			"content_block":    blocks,
		}},
		"option": map[string]any{
			"need_create_conversation": true,
			"send_message_scene":       "",
			"create_time_ms":           time.Now().UnixMilli(),
			"unique_key":               uuid.NewString(),
			"agent_mode":               model.AgentMode,
			"need_deep_think":          model.ItemID,
			"conversation_mode":        2,
			"conversation_init_option": map[string]any{"need_ack_conversation": true},
			"conversation_init_ext": map[string]any{
				"model_item_key":   model.Key,
				"mode_id":          model.ModeID,
				"reasoning_effort": strconv.Itoa(level),
			},
			"model_config": modelConfig,
			"aggregate_params": map[string]any{
				"conversation_mode": "2",
				"mode_id":           model.ModeID,
				"model_item_key":    model.Key,
				"agent_mode":        strconv.Itoa(model.AgentMode),
				"reasoning_effort":  strconv.Itoa(level),
				"provider_id":       providerID,
			},
			"sse_recv_event_options":    map[string]any{"support_chunk_delta": true},
			"support_lazy_fetch_stream": false,
			"recovery_option": map[string]any{
				"is_recovery":            false,
				"req_create_time_sec":    time.Now().Unix(),
				"append_sse_event_scene": 0,
			},
			"message_from":                0,
			"scene_type":                  0,
			"collect_id":                  "",
			"is_audio":                    false,
			"answer_with_suggest":         false,
			"tts_switch":                  false,
			"click_clear_context":         false,
			"from_suggest":                false,
			"is_regen":                    false,
			"is_replace":                  false,
			"disable_sse_cache":           false,
			"select_text_action":          "",
			"start_seq":                   0,
			"regen_query_id":              []any{},
			"edit_query_id":               []any{},
			"regen_instruction":           "",
			"is_ai_playground":            false,
			"is_old_user":                 false,
			"message_storage_type":        0,
			"related_deleted_message_ids": map[string]any{},
			"connector_info_list":         []any{},
		},
		"chat_ability": map[string]any{},
		"user_context": []any{},
		"ext": map[string]any{
			"is_finish":      "1",
			"agent_mode":     strconv.Itoa(model.AgentMode),
			"use_deep_think": strconv.Itoa(model.ItemID),
		},
	}
	return body, localID
}

// --- tool-call envelope decoding ---

type doubaoDecodedReply struct {
	Content   string
	ToolCalls []schemas.ChatAssistantMessageToolCall
}

func decodeDoubaoReply(text string, prepared *doubaoPrepared) (*doubaoDecodedReply, error) {
	if len(prepared.tools) == 0 {
		return &doubaoDecodedReply{Content: text}, nil
	}
	value, parseErr := extractDoubaoToolJSON(text)
	required := prepared.toolChoice == "required" || (prepared.toolChoice != "auto" && prepared.toolChoice != "none")
	if value == nil {
		if required {
			return nil, &doubaoError{status: 502, code: "invalid_tool_response",
				message: "豆包没有按要求返回工具调用"}
		}
		_ = parseErr
		return &doubaoDecodedReply{Content: text}, nil
	}
	content, _ := value["content"].(string)
	rawCalls, _ := value["tool_calls"].([]any)
	declared := map[string]bool{}
	for _, tool := range prepared.tools {
		if tool.Function != nil {
			declared[tool.Function.Name] = true
		}
	}
	var calls []schemas.ChatAssistantMessageToolCall
	for _, raw := range rawCalls {
		call, _ := raw.(map[string]any)
		name, _ := call["name"].(string)
		if name == "" || !declared[name] {
			continue
		}
		args := "{}"
		switch a := call["arguments"].(type) {
		case string:
			if a != "" {
				args = a
			}
		case map[string]any:
			if raw, err := schemas.MarshalSorted(a); err == nil {
				args = string(raw)
			}
		case nil:
		default:
			if raw, err := json.Marshal(a); err == nil {
				args = string(raw)
			}
		}
		if !json.Valid([]byte(args)) {
			continue
		}
		calls = append(calls, schemas.ChatAssistantMessageToolCall{
			Index: uint16(len(calls)),
			Type:  schemas.Ptr("function"),
			ID:    schemas.Ptr("call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]),
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr(name),
				Arguments: args,
			},
		})
		if !prepared.parallel && len(calls) >= 1 {
			break
		}
	}
	if len(calls) == 0 {
		if required {
			return nil, &doubaoError{status: 502, code: "invalid_tool_response",
				message: "豆包没有按要求返回工具调用"}
		}
		if content == "" {
			content = text
		}
		return &doubaoDecodedReply{Content: content}, nil
	}
	return &doubaoDecodedReply{Content: content, ToolCalls: calls}, nil
}

var doubaoFencePattern = regexp.MustCompile("(?s)```[a-zA-Z]*\\s*(.*?)```")

func extractDoubaoToolJSON(text string) (map[string]any, error) {
	trimmed := strings.TrimSpace(text)
	var attempts []string
	if m := doubaoFencePattern.FindStringSubmatch(trimmed); m != nil {
		attempts = append(attempts, strings.TrimSpace(m[1]))
	}
	attempts = append(attempts, trimmed)
	if first, last := strings.Index(trimmed, "{"), strings.LastIndex(trimmed, "}"); first >= 0 && last > first {
		attempts = append(attempts, trimmed[first:last+1])
	}
	var lastErr error
	for _, candidate := range attempts {
		if candidate == "" {
			continue
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(candidate), &value); err != nil {
			lastErr = err
			continue
		}
		if _, ok := value["tool_calls"]; ok {
			return value, nil
		}
		lastErr = errors.New("no tool_calls field")
	}
	return nil, lastErr
}

// --- quota wall (HTTP 200 body) detection ---

var doubaoWallPhrases = []string{
	"额度已用完", "额度用完", "免费额度已用完", "积分已用完", "积分不足", "额度不足", "已达到上限", "用量已达上限",
}

var doubaoWallRecovery = regexp.MustCompile(`预计|恢复|重置|将于|下次`)

// doubaoWallProbe decides from the reply head: wall=true when it is a quota
// wall, hold=true when more text is needed before deciding.
func doubaoWallProbe(head string) (wall, hold bool) {
	runes := []rune(head)
	opening := runes
	if len(opening) > 40 {
		opening = opening[:40]
	}
	trigger := false
	for _, phrase := range doubaoWallPhrases {
		if strings.Contains(string(opening), phrase) {
			trigger = true
			break
		}
	}
	if !trigger {
		// A wall phrase could still start inside the first 40 runes.
		return false, len(runes) < 40
	}
	window := runes
	if len(window) > 120 {
		window = window[:120]
	}
	if doubaoWallRecovery.MatchString(string(window)) {
		return true, false
	}
	return false, len(runes) < 120
}

func doubaoEstimateTokens(text string) int {
	tokens := 0
	other := 0
	for _, r := range text {
		if r > 0x2e7f {
			tokens++
		} else {
			other++
		}
	}
	return tokens + other/4
}

// --- SSE event stream ---

type doubaoDelta struct {
	Content   string
	Reasoning string
}

type doubaoBlock struct {
	blockType int
	parentID  string
	text      string
}

type doubaoStreamParser struct {
	blocks       map[string]*doubaoBlock
	lastChunkKey string
	produced     bool
	finished     bool
	brief        string
	usage        map[string]any
	conversation string
}

func newDoubaoStreamParser() *doubaoStreamParser {
	return &doubaoStreamParser{blocks: map[string]*doubaoBlock{}}
}

func doubaoBlocksOf(holder map[string]any) []map[string]any {
	if holder == nil {
		return nil
	}
	if raw, ok := holder["content_block"].([]any); ok {
		return doubaoMapList(raw)
	}
	switch content := holder["content"].(type) {
	case []any:
		return doubaoMapList(content)
	case map[string]any:
		if raw, ok := content["content_block"].([]any); ok {
			return doubaoMapList(raw)
		}
	case string:
		trimmed := strings.TrimSpace(content)
		if strings.HasPrefix(trimmed, "[") {
			var parsed []any
			if json.Unmarshal([]byte(trimmed), &parsed) == nil {
				return doubaoMapList(parsed)
			}
		}
		if trimmed != "" {
			return []map[string]any{{
				"block_id":   "text",
				"block_type": float64(10000),
				"content":    map[string]any{"text_block": map[string]any{"text": content}},
			}}
		}
	}
	return nil
}

func doubaoMapList(raw []any) []map[string]any {
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func doubaoBlockText(block map[string]any) (string, bool) {
	content, _ := block["content"].(map[string]any)
	if content == nil {
		return "", false
	}
	if tb, ok := content["text_block"].(map[string]any); ok {
		if text, ok := tb["text"].(string); ok {
			return text, true
		}
		return "", false
	}
	// Desktop profile thinking blocks carry titles, not full text.
	if tb, ok := content["thinking_block"].(map[string]any); ok {
		for _, key := range []string{"finish_title", "streaming_title", "title"} {
			if text, ok := tb[key].(string); ok && text != "" {
				return text, true
			}
		}
	}
	return "", false
}

// apply folds block updates into the block table and returns text deltas.
func (p *doubaoStreamParser) apply(messageID string, updates []map[string]any, operation int) ([]doubaoDelta, error) {
	var deltas []doubaoDelta
	for _, block := range updates {
		blockID := doubaoAnyString(block, "block_id")
		if blockID == "" {
			continue
		}
		key := messageID + ":" + blockID
		prior := p.blocks[key]
		patchType := operation
		if v, ok := doubaoNum(block["patch_type"]); ok {
			patchType = int(v)
		}
		if patchType == 3 || block["is_deleted"] == true {
			if prior != nil && prior.text != "" {
				return deltas, &doubaoError{status: 502, code: "replaced_stream", message: "豆包撤回了已发送的内容"}
			}
			delete(p.blocks, key)
			continue
		}
		if patchType != 1 && patchType != 2 {
			continue
		}
		current := &doubaoBlock{}
		if prior != nil {
			*current = *prior
		}
		if v, ok := doubaoNum(block["block_type"]); ok {
			current.blockType = int(v)
		}
		if parent := doubaoAnyString(block, "parent_id"); parent != "" {
			current.parentID = parent
		}
		p.blocks[key] = current
		text, hasText := doubaoBlockText(block)
		if !hasText {
			continue
		}
		next := text
		if patchType == 1 {
			next = current.text + text
		}
		if !strings.HasPrefix(next, current.text) {
			return deltas, &doubaoError{status: 502, code: "replaced_stream", message: "豆包改写了已发送的内容"}
		}
		delta := next[len(current.text):]
		current.text = next
		if delta == "" {
			continue
		}
		reasoning := current.blockType == 10040
		parent := current
		seen := map[string]bool{}
		for parent.parentID != "" && !seen[parent.parentID] {
			seen[parent.parentID] = true
			nextParent := p.blocks[messageID+":"+parent.parentID]
			if nextParent == nil {
				break
			}
			parent = nextParent
			if parent.blockType == 10040 {
				reasoning = true
			}
		}
		p.produced = true
		if reasoning {
			deltas = append(deltas, doubaoDelta{Reasoning: delta})
		} else {
			deltas = append(deltas, doubaoDelta{Content: delta})
		}
	}
	return deltas, nil
}

// feed consumes one SSE event.
func (p *doubaoStreamParser) feed(event string, data map[string]any) ([]doubaoDelta, error) {
	switch event {
	case "gateway-error":
		return nil, doubaoUpstreamError(data, 0)
	case "STREAM_ERROR":
		return nil, doubaoUpstreamError(data, 0)
	case "SSE_ACK":
		if meta, ok := data["ack_client_meta"].(map[string]any); ok {
			if id := doubaoAnyString(meta, "conversation_id"); doubaoIsNumericID(id) {
				p.conversation = id
			}
		}
		return nil, nil
	case "SSE_REPLY_END":
		p.finished = true
		if attr, ok := data["msg_finish_attr"].(map[string]any); ok {
			if brief, ok := attr["brief"].(string); ok && brief != "" {
				p.brief = brief
			}
		}
		return nil, nil
	case "FULL_MSG_NOTIFY":
		message, _ := data["message"].(map[string]any)
		if message == nil {
			return nil, nil
		}
		if userType, _ := doubaoNum(message["user_type"]); userType != 2 {
			return nil, nil
		}
		return p.apply(doubaoAnyString(message, "message_id"), doubaoBlocksOf(message), 2)
	case "STREAM_MSG_NOTIFY":
		meta, _ := data["meta"].(map[string]any)
		content, _ := data["content"].(map[string]any)
		return p.apply(doubaoAnyString(meta, "message_id"), doubaoBlocksOf(content), 2)
	case "STREAM_CHUNK":
		var deltas []doubaoDelta
		patches, _ := data["patch_op"].([]any)
		for _, raw := range patches {
			patch, _ := raw.(map[string]any)
			if patch == nil {
				continue
			}
			patchObject, _ := doubaoNum(patch["patch_object"])
			patchValue, _ := patch["patch_value"].(map[string]any)
			if patchObject == 50 {
				if ext, ok := patchValue["ext"].(map[string]any); ok {
					if rawUsage, ok := ext["context_window_usage"].(string); ok {
						var usage map[string]any
						if json.Unmarshal([]byte(rawUsage), &usage) == nil {
							p.usage = usage
						}
					}
				}
				continue
			}
			if patchObject != 1 {
				continue
			}
			patchType, _ := doubaoNum(patch["patch_type"])
			if patchType == 0 {
				patchType = 2
			}
			blocks := doubaoBlocksOf(patchValue)
			got, err := p.apply(doubaoAnyString(data, "message_id"), blocks, int(patchType))
			deltas = append(deltas, got...)
			if err != nil {
				return deltas, err
			}
			if len(blocks) == 1 {
				p.lastChunkKey = doubaoAnyString(data, "message_id") + ":" + doubaoAnyString(blocks[0], "block_id")
			}
		}
		return deltas, nil
	case "CHUNK_DELTA":
		text, _ := data["text"].(string)
		if text == "" {
			return nil, nil
		}
		if p.lastChunkKey == "" {
			return nil, &doubaoError{status: 502, code: "invalid_stream", message: "豆包增量缺少文本块上下文"}
		}
		parts := strings.SplitN(p.lastChunkKey, ":", 2)
		prior := p.blocks[p.lastChunkKey]
		blockType := 10000
		parentID := ""
		if prior != nil {
			blockType = prior.blockType
			parentID = prior.parentID
		}
		return p.apply(parts[0], []map[string]any{{
			"block_id":   parts[1],
			"block_type": float64(blockType),
			"parent_id":  parentID,
			"patch_type": float64(1),
			"content":    map[string]any{"text_block": map[string]any{"text": text}},
		}}, 1)
	}
	if code := doubaoAnyInt64(data, "error_code"); code != 0 {
		return nil, doubaoUpstreamError(data, 0)
	}
	if details, ok := data["error_details"].(map[string]any); ok && details["has_error"] == true {
		return nil, doubaoUpstreamError(data, 0)
	}
	return nil, nil
}

// readDoubaoSSE parses the event stream, invoking emit per delta. It returns
// after EOF; termination validity is judged by the parser state.
func readDoubaoSSE(ctx context.Context, body io.Reader, parser *doubaoStreamParser, emit func(doubaoDelta) error) error {
	reader := bufio.NewReaderSize(body, 32*1024)
	var eventName string
	var dataLines []string
	flush := func() error {
		if eventName == "" && len(dataLines) == 0 {
			return nil
		}
		name := eventName
		if name == "" {
			name = "message"
		}
		raw := strings.Join(dataLines, "\n")
		eventName = ""
		dataLines = nil
		var data map[string]any
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &data); err != nil {
				data = map[string]any{"message": raw}
			}
		}
		if data == nil {
			data = map[string]any{}
		}
		deltas, err := parser.feed(name, data)
		for _, delta := range deltas {
			if emitErr := emit(delta); emitErr != nil {
				return emitErr
			}
		}
		return err
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := reader.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if flushErr := flush(); flushErr != nil {
				return flushErr
			}
		} else if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(line[len("event:"):])
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(line[len("data:"):]))
		}
		if err != nil {
			if err == io.EOF {
				return flush()
			}
			return err
		}
	}
}

// deleteDoubaoConversation removes the temporary conversation (best effort).
func (m *Manager) deleteDoubaoConversation(ctx context.Context, snap *doubaoSnapshot, conversationID, localID string) {
	if conversationID == "" && localID != "" {
		conversationID = m.findDoubaoConversation(ctx, snap, localID)
	}
	if conversationID == "" {
		return
	}
	_, _ = m.doubaoIM(ctx, snap, "/im/conversation/batch_del_user_conv", 4171,
		"batch_delete_user_conversation_uplink_body", map[string]any{
			"conversation_id":   []string{conversationID},
			"delete_all":        false,
			"conversation_type": 3,
		})
}

func (m *Manager) findDoubaoConversation(ctx context.Context, snap *doubaoSnapshot, localID string) string {
	cursor := "0"
	for page := 0; page < 5; page++ {
		direction := 1
		if cursor == "0" {
			direction = 3
		}
		data, err := m.doubaoIM(ctx, snap, "/im/chain/recent_conv", 3200,
			"pull_recent_conv_chain_uplink_body", map[string]any{
				"api_version":            1,
				"conv_version":           doubaoAtoi(cursor),
				"direction":              direction,
				"limit":                  50,
				"message_count_per_conv": 0,
				"option": map[string]any{
					"not_need_message":           true,
					"need_complete_conversation": true,
					"need_coco_conversation":     true,
					"need_coco_bot":              true,
				},
			})
		if err != nil {
			return ""
		}
		chain, _ := data["pull_recent_conv_chain_downlink_body"].(map[string]any)
		if chain == nil || doubaoAnyString(chain, "user_id") != snap.uid {
			return ""
		}
		cells, _ := chain["cells"].([]any)
		for _, raw := range cells {
			cell, _ := raw.(map[string]any)
			conv, _ := cell["conversation"].(map[string]any)
			if conv == nil {
				continue
			}
			extra, _ := conv["conv_extra"].(map[string]any)
			if doubaoAnyString(extra, "local_conversation_id") != localID {
				continue
			}
			if doubaoAnyString(conv, "bot_id") != snap.bot {
				return ""
			}
			if id := doubaoAnyString(conv, "conversation_id"); doubaoIsNumericID(id) {
				return id
			}
			return ""
		}
		if chain["has_more"] != true {
			return ""
		}
		cursor = doubaoAnyString(chain, "next_conv_version")
		if !doubaoIsNumericID(cursor) {
			return ""
		}
	}
	return ""
}

func doubaoAtoi(s string) int64 {
	var n int64
	fmt.Sscanf(s, "%d", &n)
	return n
}

func (m *Manager) doubaoIM(ctx context.Context, snap *doubaoSnapshot, path string, cmd int, key string, body map[string]any) (map[string]any, error) {
	resp, err := m.doubaoRequest(ctx, snap, http.MethodPost, path, map[string]any{
		"cmd":         cmd,
		"sequence_id": uuid.NewString(),
		"channel":     2,
		"version":     "1",
		"uplink_body": map[string]any{key: body},
	}, nil, map[string]string{"Content-Type": "application/json; encoding=utf-8"}, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxJSONBytes+1))
	if err != nil || len(raw) > doubaoMaxJSONBytes {
		return nil, errors.New("doubao conversation api response too large")
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errors.New("doubao conversation api returned non-JSON")
	}
	if code, _ := doubaoNum(payload["status_code"]); code != 0 {
		return nil, fmt.Errorf("doubao conversation api failed (%d)", code)
	}
	downlink, _ := payload["downlink_body"].(map[string]any)
	if downlink == nil {
		return nil, errors.New("doubao conversation api missing downlink_body")
	}
	return downlink, nil
}

// doubaoChatStream runs one inference request. Synchronous failures (auth,
// model, prompt, cooldown, image upload) return an error; upstream streaming
// failures arrive as error chunks. No automatic retry: a failed request is
// reported, never replayed against the account.
func (p *Provider) doubaoChatStream(ctx *schemas.BifrostContext, hook schemas.PostHookRunner, final func(context.Context), r *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if hook == nil {
		hook = identityHook
	}
	if providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return nil, providerUtils.NewBifrostBadRequestError("large payload passthrough is not supported for local account providers")
	}
	prepared, err := prepareDoubaoRequest(r)
	if err != nil {
		return nil, doubaoToBifrostError(err)
	}
	snap, err := p.account.doubaoReady(ctx, false)
	if err != nil {
		return nil, doubaoToBifrostError(err)
	}
	if left := p.account.doubaoChallengeLeft(ctx, snap); left > 0 {
		return nil, doubaoToBifrostError(&doubaoError{
			status: 403, code: "captcha_required",
			message: fmt.Sprintf("豆包风控冷却中（约 %d 分钟后自动恢复）。打开 https://www.doubao.com/chat/ 手动发一句话，过掉验证后再试", int(left.Minutes())+1),
		})
	}
	catalog, _, err := p.account.doubaoCatalog(ctx, snap, false)
	if err != nil {
		return nil, doubaoToBifrostError(err)
	}
	model, level, err := selectDoubaoModel(catalog, prepared.modelID, prepared.effort)
	if err != nil {
		return nil, doubaoToBifrostError(err)
	}
	var attachments []map[string]any
	for _, imageURL := range prepared.images {
		attachment, uploadErr := p.account.uploadDoubaoImage(ctx, snap, imageURL)
		if uploadErr != nil {
			return nil, doubaoToBifrostError(uploadErr)
		}
		attachments = append(attachments, attachment)
	}
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)

	isResponsesFallback := false
	var responsesState *schemas.ChatToResponsesStreamState
	if v, ok := ctx.Value(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback).(bool); ok && v {
		isResponsesFallback = true
		responsesState = schemas.AcquireChatToResponsesStreamState()
	}

	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)
	chunkID := "chatcmpl-" + uuid.NewString()
	created := int(time.Now().Unix())
	modelName := string(schemas.DoubaoWork) + "/" + model.ID
	start := time.Now()

	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, final)
		defer func() {
			if responsesState != nil {
				schemas.ReleaseChatToResponsesStreamState(responsesState)
			}
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, hook, responseChan, p.logger, final)

		chunkIndex := -1
		var pendingFinal *schemas.BifrostResponsesStreamResponse
		sendChat := func(resp *schemas.BifrostChatResponse) {
			chunkIndex++
			resp.ExtraFields.ChunkIndex = chunkIndex
			resp.ExtraFields.Latency = time.Since(start).Milliseconds()
			if isResponsesFallback {
				for _, ev := range resp.ToBifrostResponsesStreamResponse(responsesState) {
					ev.ExtraFields.ChunkIndex = ev.SequenceNumber
					ev.ExtraFields.ConvertedRequestType = schemas.ChatCompletionRequest
					if ev.Type == schemas.ResponsesStreamResponseTypeCompleted || ev.Type == schemas.ResponsesStreamResponseTypeIncomplete {
						pendingFinal = ev
						continue
					}
					ev.ExtraFields.Latency = time.Since(start).Milliseconds()
					providerUtils.ProcessAndSendResponse(ctx, hook, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, ev, nil, nil, nil), responseChan, final)
				}
				return
			}
			providerUtils.ProcessAndSendResponse(ctx, hook, providerUtils.GetBifrostResponseForStreamResponse(nil, resp, nil, nil, nil, nil), responseChan, final)
		}
		sendDelta := func(content, reasoning string, toolCalls []schemas.ChatAssistantMessageToolCall, finish *string, usage *schemas.BifrostLLMUsage) {
			delta := &schemas.ChatStreamResponseChoiceDelta{}
			if chunkIndex < 0 {
				delta.Role = schemas.Ptr("assistant")
			}
			if content != "" {
				delta.Content = schemas.Ptr(content)
			}
			if reasoning != "" {
				delta.Reasoning = schemas.Ptr(reasoning)
			}
			if len(toolCalls) > 0 {
				delta.ToolCalls = toolCalls
			}
			sendChat(&schemas.BifrostChatResponse{
				ID:      chunkID,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   modelName,
				Choices: []schemas.BifrostResponseChoice{{
					Index:                    0,
					FinishReason:             finish,
					ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{Delta: delta},
				}},
				Usage: usage,
			})
		}
		fail := func(err error) {
			if de, ok := err.(*doubaoError); ok && de.code == "captcha_required" {
				p.account.noteDoubaoChallenge()
			}
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendBifrostError(ctx, hook, doubaoToBifrostError(err), responseChan, p.logger, final)
		}

		release, err := p.account.acquireDoubaoSerial(ctx)
		if err != nil {
			fail(err)
			return
		}
		defer release()

		body, localID := doubaoUpstreamBody(snap, prepared, model, level, attachments)
		resp, err := p.account.doubaoRequest(ctx, snap, http.MethodPost, "/chat/completion", body, nil,
			map[string]string{"Accept": "text/event-stream"}, true)
		if err != nil {
			fail(err)
			return
		}
		parser := newDoubaoStreamParser()
		defer func() {
			resp.Body.Close()
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			p.account.deleteDoubaoConversation(cleanupCtx, snap, parser.conversation, localID)
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxJSONBytes))
			var payload map[string]any
			if json.Unmarshal(raw, &payload) != nil {
				payload = map[string]any{"message": string(raw)}
			}
			fail(doubaoUpstreamError(payload, resp.StatusCode))
			return
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxJSONBytes))
			var payload map[string]any
			if json.Unmarshal(raw, &payload) != nil {
				payload = map[string]any{"message": string(raw)}
			}
			fail(doubaoUpstreamError(payload, resp.StatusCode))
			return
		}

		toolsEnabled := len(prepared.tools) > 0
		var contentBuf, reasoningBuf strings.Builder
		wallProbe := ""
		wallProbing := true
		emit := func(delta doubaoDelta) error {
			if delta.Reasoning != "" {
				reasoningBuf.WriteString(delta.Reasoning)
				sendDelta("", delta.Reasoning, nil, nil, nil)
			}
			if delta.Content == "" {
				return nil
			}
			contentBuf.WriteString(delta.Content)
			if toolsEnabled {
				// Tool envelope must be parsed whole; buffer content.
				return nil
			}
			if wallProbing {
				wallProbe += delta.Content
				wall, hold := doubaoWallProbe(wallProbe)
				if wall {
					return &doubaoError{status: 429, code: "quota_exhausted",
						message: strings.TrimSpace(wallProbe)}
				}
				if hold {
					return nil
				}
				wallProbing = false
				sendDelta(wallProbe, "", nil, nil, nil)
				wallProbe = ""
				return nil
			}
			sendDelta(delta.Content, "", nil, nil, nil)
			return nil
		}

		idle := &doubaoIdleReader{reader: resp.Body, timeout: doubaoStreamIdleTimout}
		readErr := readDoubaoSSE(ctx, idle, parser, emit)
		if readErr != nil {
			fail(readErr)
			return
		}
		if !parser.finished {
			fail(&doubaoError{status: 502, code: "incomplete_stream", message: "豆包事件流提前结束"})
			return
		}
		content := contentBuf.String()
		if content == "" && parser.brief != "" {
			content = parser.brief
			if !toolsEnabled && wallProbing {
				if wall, _ := doubaoWallProbe(content); wall {
					fail(&doubaoError{status: 429, code: "quota_exhausted", message: strings.TrimSpace(content)})
					return
				}
			}
			if !toolsEnabled {
				sendDelta(content, "", nil, nil, nil)
				wallProbe = ""
				wallProbing = false
			}
		}
		if !parser.produced && content == "" {
			fail(&doubaoError{status: 502, code: "empty_stream", message: "豆包事件流没有回复正文"})
			return
		}
		if wallProbing && wallProbe != "" {
			if wall, _ := doubaoWallProbe(wallProbe); wall {
				fail(&doubaoError{status: 429, code: "quota_exhausted", message: strings.TrimSpace(wallProbe)})
				return
			}
			if !toolsEnabled {
				sendDelta(wallProbe, "", nil, nil, nil)
			}
			wallProbe = ""
		}

		decoded, err := decodeDoubaoReply(content, prepared)
		if err != nil {
			fail(err)
			return
		}
		usage := doubaoUsage(prepared.prompt, content+reasoningBuf.String(), parser.usage)
		ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)
		finish := "stop"
		if len(decoded.ToolCalls) > 0 {
			finish = "tool_calls"
		}
		if toolsEnabled {
			sendDelta(decoded.Content, "", decoded.ToolCalls, schemas.Ptr(finish), usage)
		} else {
			sendDelta("", "", nil, schemas.Ptr(finish), usage)
		}
		if isResponsesFallback && pendingFinal != nil {
			if pendingFinal.Response != nil {
				pendingFinal.Response.Usage = usage.ToResponsesResponseUsage()
			}
			pendingFinal.ExtraFields.Latency = time.Since(start).Milliseconds()
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendResponse(ctx, hook, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, pendingFinal, nil, nil, nil), responseChan, final)
		}
	}()
	return responseChan, nil
}

func doubaoUsage(prompt, completion string, reported map[string]any) *schemas.BifrostLLMUsage {
	promptTokens := doubaoEstimateTokens(prompt)
	if reported != nil {
		total := int64(0)
		for _, key := range []string{"system_prompt", "messages", "skills", "tools"} {
			if v, ok := doubaoNum(reported[key]); ok {
				total += v
			}
		}
		if total > 0 {
			promptTokens = int(total)
		}
	}
	completionTokens := doubaoEstimateTokens(completion)
	return &schemas.BifrostLLMUsage{
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      promptTokens + completionTokens,
	}
}

// doubaoIdleReader bounds stream silence without capping total duration.
type doubaoIdleReader struct {
	reader  io.Reader
	timeout time.Duration
}

func (r *doubaoIdleReader) Read(p []byte) (int, error) {
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		n, err := r.reader.Read(p)
		ch <- result{n, err}
	}()
	select {
	case res := <-ch:
		return res.n, res.err
	case <-time.After(r.timeout):
		return 0, &doubaoError{status: 504, code: "upstream_idle",
			message: fmt.Sprintf("豆包上游超过 %d 秒没有新数据，已中断", int(r.timeout.Seconds()))}
	}
}
