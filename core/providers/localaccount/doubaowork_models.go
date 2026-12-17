package localaccount

// Doubao Work model menu: the office (work mode) model list is not served by
// a clean JSON endpoint. brief_list usually returns only the skill entry
// list; the full menu is SSR-inlined into the /chat page. So the catalog is
// brief_list ∪ SSR ∪ built-in baseline, merged add-only: SSR menus differ by
// account type and must never shrink the baseline. need_upgrade entries are
// never exposed.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

type doubaoModel struct {
	ID               string
	Name             string
	Key              string
	ItemID           int
	ModeID           string
	AgentMode        int
	ExtraParams      map[string]any
	MemoryProfileKey string
	Levels           map[string]int // effort name -> upstream level
	DefaultEffort    string
	Context          int
	Rate             *float64
	Free             bool
	RateText         string
}

var doubaoEffortNames = map[int]string{
	3: "low", 4: "medium", 5: "high", 6: "xhigh", 7: "max", 8: "auto",
}

var doubaoEffortByName = map[string]int{
	"low": 3, "medium": 4, "high": 5, "xhigh": 6, "max": 7, "auto": 8,
}

// Stable public ids. Upstream keys drift (person-qwen4-max vs
// person-qwen-4-max, optional date suffixes); the public id must not.
var doubaoStableIDs = map[string]string{
	"person-qwen4-max":               "qwen4-max",
	"person-qwen-4-max":              "qwen4-max",
	"person-qwen3-8-max":             "qwen3-8-max",
	"person-qwen-3.8-max":            "qwen3-8-max",
	"person-qwen3-8-flash":           "qwen3-8-flash",
	"person-qwen-3.8-flash":          "qwen3-8-flash",
	"person-mimo-v2-6-pro":           "mimo-v2-6-pro",
	"person-mimo-v2.6-pro":           "mimo-v2-6-pro",
	"person-mimo-v2-6-flash":         "mimo-v2-6-flash",
	"person-mimo-v2.6-flash":         "mimo-v2-6-flash",
	"person-glm-5-4":                 "glm-5-4",
	"person-glm-5.4":                 "glm-5-4",
	"person-glm-5-3":                 "glm-5-3",
	"person-glm-5.3":                 "glm-5-3",
	"person-glm-5-3-flash":           "glm-5-3-flash",
	"person-glm-5.3-flash":           "glm-5-3-flash",
	"person-kimi-k3":                 "kimi-k3",
	"person-kimi-k3-1-pro":           "kimi-k3-1-pro",
	"person-kimi-k3.1-pro":           "kimi-k3-1-pro",
	"person-kimi-k3-1-pro-highspeed": "kimi-k3-1-pro-highspeed",
	"person-deepseek-v4-pro-ga":      "deepseek-v4-pro-ga",
	"person-deepseek-v4-pro":         "deepseek-v4-pro",
	"person-deepseek-v4-1-flash":     "deepseek-v4-1-flash",
	"person-deepseek-v4.1-flash":     "deepseek-v4-1-flash",
	"person-minimax-m4":              "minimax-m4",
	"person-step-5":                  "step-5",
}

var doubaoDateSuffix = regexp.MustCompile(`-\d{6}$`)
var doubaoNonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func doubaoSlugify(name, key string) string {
	if doubaoIsNumericID(key) || key == "0" {
		alias := map[string]string{"0": "fast", "3": "expert", "5": "pro", "9": "auto"}
		if id, ok := alias[key]; ok {
			return id
		}
		fromName := doubaoNonSlug.ReplaceAllString(strings.ToLower(name), "-")
		fromName = strings.Trim(fromName, "-")
		if strings.ContainsAny(fromName, "abcdefghijklmnopqrstuvwxyz") {
			return fromName
		}
		return "mode-" + key
	}
	bare := doubaoDateSuffix.ReplaceAllString(key, "")
	if id, ok := doubaoStableIDs[bare]; ok {
		return id
	}
	if id, ok := doubaoStableIDs[key]; ok {
		return id
	}
	fromKey := strings.TrimPrefix(bare, "person-")
	base := fromKey
	if !regexp.MustCompile(`^[a-z0-9.-]+$`).MatchString(fromKey) {
		base = name
	}
	return strings.Trim(doubaoNonSlug.ReplaceAllString(strings.ToLower(base), "-"), "-")
}

var doubaoOneMillionIDs = map[string]bool{
	"deepseek-v4-1-flash": true,
	"deepseek-v4-pro-ga":  true,
	"deepseek-v4-pro":     true,
}

var doubaoOneMillionKeyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^person-deepseek-v4[.-]1-flash(-|$)`),
	regexp.MustCompile(`^person-deepseek-v4-pro(-|$)`),
	regexp.MustCompile(`^person-glm-5-3(-flash)?(-|$)`),
	regexp.MustCompile(`^person-glm-5-4(-|$)`),
	regexp.MustCompile(`^person-kimi-k3(-1-pro(-highspeed)?)?(-|$)`),
	regexp.MustCompile(`^person-mimo-v2-6-flash(-|$)`),
	regexp.MustCompile(`^person-qwen4-max(-|$)`),
}

var doubaoRatePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(\d+(?:\.\d+)?)\s*[xX×]`),
	regexp.MustCompile(`(\d+(?:\.\d+)?)\s*倍`),
}

func doubaoReadRate(tags []any) (rate *float64, free bool, text string) {
	for _, t := range tags {
		tag, _ := t.(map[string]any)
		raw, _ := tag["text"].(string)
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		for _, re := range doubaoRatePatterns {
			if m := re.FindStringSubmatch(raw); m != nil {
				if v, err := strconv.ParseFloat(m[1], 64); err == nil {
					return &v, v == 0, raw
				}
			}
		}
		if strings.Contains(raw, "免费") {
			return nil, true, raw
		}
	}
	return nil, false, ""
}

// doubaoModelFromItem converts one menu item; nil means skip (need_upgrade,
// not office, unusable key/id).
func doubaoModelFromItem(item map[string]any, modeID string, modeAgentMode int) *doubaoModel {
	if sub, ok := item["subscribe_config"].(map[string]any); ok && sub["need_upgrade"] == true {
		return nil
	}
	if item["needUpgrade"] == true {
		return nil
	}
	key := doubaoAnyString(item, "model_item_key", "key")
	if key == "" {
		return nil
	}
	if modes, ok := item["conversation_mode_list"].([]any); ok && len(modes) > 0 {
		office := false
		for _, mode := range modes {
			if mode == "office" {
				office = true
			}
		}
		if !office {
			return nil
		}
	}
	name := doubaoAnyString(item, "name")
	if name == "" {
		name = key
	}
	id := doubaoSlugify(name, key)
	if id == "" {
		return nil
	}
	levels := map[string]int{}
	if cfg, ok := item["reasoning_effort_config"].(map[string]any); ok {
		if options, ok := cfg["option_list"].([]any); ok {
			for _, o := range options {
				option, _ := o.(map[string]any)
				level, _ := doubaoNum(option["level"])
				if effort, ok := doubaoEffortNames[int(level)]; ok {
					if _, dup := levels[effort]; !dup {
						levels[effort] = int(level)
					}
				}
			}
		}
	}
	if rawLevels, ok := item["levels"].([]any); ok {
		for _, l := range rawLevels {
			level, _ := doubaoNum(l)
			if effort, ok := doubaoEffortNames[int(level)]; ok {
				if _, dup := levels[effort]; !dup {
					levels[effort] = int(level)
				}
			}
		}
	}
	defaultLevel := int64(0)
	if cfg, ok := item["reasoning_effort_config"].(map[string]any); ok {
		defaultLevel, _ = doubaoNum(cfg["default_level"])
	}
	if defaultLevel == 0 {
		defaultLevel, _ = doubaoNum(item["defaultLevel"])
	}
	defaultEffort := doubaoEffortNames[int(defaultLevel)]
	if _, ok := levels[defaultEffort]; !ok {
		defaultEffort = ""
		for _, candidate := range []string{"auto", "high", "medium", "low", "xhigh", "max"} {
			if _, ok := levels[candidate]; ok {
				defaultEffort = candidate
				break
			}
		}
	}
	window, _ := doubaoNum(item["window"])
	extra := map[string]any{}
	switch raw := item["model_extra_params"].(type) {
	case map[string]any:
		for k, v := range raw {
			extra[k] = v
		}
	case string:
		_ = json.Unmarshal([]byte(raw), &extra)
	}
	if w, ok := doubaoNum(extra["total_window_size"]); ok && w > 0 {
		window = w
	}
	if _, ok := extra["total_window_size"]; !ok && window > 0 {
		extra["total_window_size"] = strconv.FormatInt(window, 10)
	}
	if _, ok := extra["memory_profile"]; !ok {
		if window >= 300000 {
			extra["memory_profile"] = "300k_230"
		} else {
			extra["memory_profile"] = "256k"
		}
	}
	tags, _ := item["tag_list"].([]any)
	if len(tags) == 0 {
		if tag := doubaoAnyString(item, "tag"); tag != "" {
			tags = []any{map[string]any{"text": tag}}
		}
	}
	rate, free, rateText := doubaoReadRate(tags)
	tagText := rateText
	if tagText == "" && len(tags) > 0 {
		if first, ok := tags[0].(map[string]any); ok {
			tagText, _ = first["text"].(string)
		}
	}
	oneMillion := false
	if cfg, ok := item["context_length_config"].(map[string]any); ok {
		if options, ok := cfg["option_list"].([]any); ok {
			for _, o := range options {
				if option, ok := o.(map[string]any); ok && option["key"] == "1m" {
					oneMillion = true
				}
			}
		} else {
			oneMillion = doubaoSupportsOneMillion(id, key)
		}
	} else {
		oneMillion = doubaoSupportsOneMillion(id, key)
	}
	itemID, _ := doubaoNum(item["item_id"])
	if itemID == 0 {
		itemID, _ = doubaoNum(item["itemId"])
	}
	agentMode := modeAgentMode
	if v, ok := doubaoNum(item["agent_mode"]); ok && v != 0 {
		agentMode = int(v)
	} else if v, ok := doubaoNum(item["agentMode"]); ok && v != 0 {
		agentMode = int(v)
	}
	if agentMode == 0 {
		agentMode = 1
	}
	model := &doubaoModel{
		ID:            id,
		Name:          name,
		Key:           key,
		ItemID:        int(itemID),
		ModeID:        modeID,
		AgentMode:     agentMode,
		ExtraParams:   extra,
		Levels:        levels,
		DefaultEffort: defaultEffort,
		Context:       int(window),
		Rate:          rate,
		Free:          free,
		RateText:      tagText,
	}
	if oneMillion {
		model.MemoryProfileKey = "1m"
		model.Context = 1_000_000
	}
	return model
}

func doubaoSupportsOneMillion(id, key string) bool {
	if doubaoOneMillionIDs[id] {
		return true
	}
	for _, re := range doubaoOneMillionKeyPatterns {
		if re.MatchString(key) {
			return true
		}
	}
	return false
}

// parseDoubaoMenu extracts the office model catalog from a modeSelectData or
// menuConfV2 shaped payload. Returns nil when the shape does not match.
func parseDoubaoMenu(payload map[string]any) map[string]*doubaoModel {
	data := payload
	if inner, ok := payload["data"].(map[string]any); ok {
		data = inner
	}
	conf, _ := data["menuConfV2"].(map[string]any)
	if conf == nil {
		if msd, ok := data["modeSelectData"].(map[string]any); ok {
			conf, _ = msd["menuConfV2"].(map[string]any)
		}
	}
	if conf == nil {
		return nil
	}
	modeList, _ := conf["mode_list"].(map[string]any)
	modes, _ := modeList["item_list"].([]any)
	for _, m := range modes {
		mode, _ := m.(map[string]any)
		if mode == nil || mode["default_conversation_mode"] != "office" {
			continue
		}
		modelList, _ := mode["model_list"].(map[string]any)
		items, _ := modelList["item_list"].([]any)
		if len(items) == 0 {
			continue
		}
		modeID := doubaoAnyString(mode, "mode_id")
		modeAgent, _ := doubaoNum(mode["agent_mode"])
		catalog := map[string]*doubaoModel{}
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			if model := doubaoModelFromItem(item, modeID, int(modeAgent)); model != nil {
				if _, dup := catalog[model.ID]; !dup {
					catalog[model.ID] = model
				}
			}
		}
		if len(catalog) > 0 {
			return catalog
		}
	}
	return nil
}

// parseDoubaoSSRModels scans /chat HTML for inlined menu JSON.
func parseDoubaoSSRModels(html string) map[string]*doubaoModel {
	for _, key := range []string{`"modeSelectData"`, `"menuConfV2"`} {
		for at := 0; ; {
			found := strings.Index(html[at:], key)
			if found < 0 {
				break
			}
			at += found + len(key)
			i := at
			for i < len(html) && (html[i] == ' ' || html[i] == '\t' || html[i] == '\n' || html[i] == '\r') {
				i++
			}
			if i >= len(html) || html[i] != ':' {
				continue
			}
			i++
			for i < len(html) && (html[i] == ' ' || html[i] == '\t' || html[i] == '\n' || html[i] == '\r') {
				i++
			}
			if i >= len(html) || html[i] != '{' {
				continue
			}
			end := doubaoEndOfJSONObject(html, i)
			if end < 0 {
				continue
			}
			var data map[string]any
			if err := json.Unmarshal([]byte(html[i:end]), &data); err != nil {
				continue
			}
			var catalog map[string]*doubaoModel
			if key == `"modeSelectData"` {
				catalog = parseDoubaoMenu(map[string]any{"modeSelectData": data})
			} else {
				catalog = parseDoubaoMenu(map[string]any{"menuConfV2": data})
			}
			if catalog != nil {
				return catalog
			}
		}
	}
	return nil
}

func doubaoEndOfJSONObject(source string, start int) int {
	depth := 0
	quoted := false
	escaped := false
	for i := start; i < len(source); i++ {
		c := source[i]
		if escaped {
			escaped = false
			continue
		}
		if quoted && c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

type doubaoBaselineModel struct {
	key, name, tag string
	itemID         int
	window         int
	levels         []int
	defaultLevel   int
	needUpgrade    bool
}

// Baseline menu measured from a real account's office mode (2026-11) in the
// reference implementation. need_upgrade entries are filtered at parse time.
var doubaoBaselineMenu = []doubaoBaselineModel{
	{key: "9", name: "自动", itemID: 9, window: 256000, levels: []int{3, 8, 5}, defaultLevel: 8, tag: "小额免费"},
	{key: "seed-lite-7b", name: "豆包 2.1 Lite", itemID: 10001, window: 256000, levels: []int{3, 4, 5}, defaultLevel: 5, tag: "限时优惠 0.01x"},
	{key: "5", name: "豆包 2.1 Pro", itemID: 5, window: 256000, levels: []int{3, 4, 5}, defaultLevel: 5, tag: "0.65x", needUpgrade: true},
	{key: "person-deepseek-v4-1-flash-261017", name: "DeepSeek V4.1 Flash", itemID: 10001, window: 300000, levels: []int{3, 4, 5, 6, 7}, defaultLevel: 5, tag: "限时优惠 0.01x"},
	{key: "person-kimi-k3-1-pro-261111", name: "Kimi K3.1 Pro", itemID: 10001, window: 300000, levels: []int{3, 4, 5, 6, 7}, defaultLevel: 5, tag: "0.95x"},
	{key: "person-kimi-k3-1-pro-highspeed-261111", name: "Kimi K3.1 Pro 高速", itemID: 10001, window: 300000, levels: []int{3, 4, 5, 6, 7}, defaultLevel: 5, tag: "1.44x"},
	{key: "person-kimi-k3-261111", name: "Kimi K3", itemID: 10001, window: 300000, levels: []int{3, 4, 5, 6, 7}, defaultLevel: 5, tag: "1.48x"},
	{key: "person-glm-5-3-261111", name: "GLM 5.3", itemID: 10001, window: 300000, levels: []int{3, 5, 7}, defaultLevel: 5, tag: "0.80x"},
	{key: "person-glm-5-3-flash-261111", name: "GLM 5.3 Flash", itemID: 10001, window: 300000, levels: []int{3, 5, 7}, defaultLevel: 5, tag: "0.08x"},
	{key: "person-deepseek-v4-pro-ga-260813", name: "DeepSeek V4 Pro", itemID: 10001, window: 300000, levels: []int{3, 4, 5, 6, 7}, defaultLevel: 5, tag: "0.46x"},
}

func doubaoFallbackCatalog() (map[string]*doubaoModel, []string) {
	catalog := map[string]*doubaoModel{}
	var order []string
	for _, base := range doubaoBaselineMenu {
		levels := make([]any, len(base.levels))
		for i, l := range base.levels {
			levels[i] = float64(l)
		}
		item := map[string]any{
			"key":          base.key,
			"name":         base.name,
			"itemId":       float64(base.itemID),
			"agentMode":    float64(1),
			"window":       float64(base.window),
			"levels":       levels,
			"defaultLevel": float64(base.defaultLevel),
			"needUpgrade":  base.needUpgrade,
			"tag":          base.tag,
		}
		if model := doubaoModelFromItem(item, "3", 1); model != nil {
			if _, dup := catalog[model.ID]; !dup {
				catalog[model.ID] = model
				order = append(order, model.ID)
			}
		}
	}
	return catalog, order
}

// doubaoCatalog returns the account catalog, refreshing at most once per TTL
// and backing off after failures. Online results merge add-only over the
// baseline so account-type menu differences never shrink the list.
func (m *Manager) doubaoCatalog(ctx context.Context, snap *doubaoSnapshot, force bool) (map[string]*doubaoModel, []string, error) {
	st := m.doubao()
	st.mu.Lock()
	if !force && st.catalog != nil && time.Since(st.catalogAt) < doubaoModelCacheTTL {
		catalog, order := st.catalog, st.catalogOrder
		st.mu.Unlock()
		return catalog, order, nil
	}
	if !force && st.catalog != nil && !st.catalogFailed.IsZero() && time.Since(st.catalogFailed) < doubaoModelFailBackoff {
		catalog, order := st.catalog, st.catalogOrder
		st.mu.Unlock()
		return catalog, order, nil
	}
	st.mu.Unlock()

	var live, ssr map[string]*doubaoModel
	if payload, err := m.doubaoJSON(ctx, snap, http.MethodPost, "/alice/slot/action_bar_v3/brief_list", map[string]any{
		"language_code": "zh",
		"bot_id":        snap.bot,
	}, nil); err == nil {
		live = parseDoubaoMenu(payload)
	} else if de, ok := err.(*doubaoError); ok && de.signIn {
		return nil, nil, err
	}
	if resp, err := m.doubaoRequest(ctx, snap, http.MethodGet, "/chat", nil, nil, map[string]string{"Accept": "text/html"}, false); err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, doubaoMaxHTMLBytes+1))
		resp.Body.Close()
		if readErr == nil && len(raw) <= doubaoMaxHTMLBytes && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			ssr = parseDoubaoSSRModels(string(raw))
		}
	}

	baseline, baselineOrder := doubaoFallbackCatalog()
	catalog := map[string]*doubaoModel{}
	var order []string
	merge := func(src map[string]*doubaoModel, srcOrder []string) {
		ids := srcOrder
		if ids == nil {
			for id := range src {
				ids = append(ids, id)
			}
			sort.Strings(ids)
		}
		for _, id := range ids {
			if _, dup := catalog[id]; !dup {
				catalog[id] = src[id]
				order = append(order, id)
			}
		}
	}
	merge(live, nil)
	merge(ssr, nil)
	merge(baseline, baselineOrder)

	source := "baseline"
	if ssr != nil {
		source = "ssr"
	} else if live != nil {
		source = "live"
	}
	st.mu.Lock()
	st.catalog = catalog
	st.catalogOrder = order
	st.catalogAt = time.Now()
	st.catalogSource = source
	if live == nil && ssr == nil {
		st.catalogFailed = time.Now()
	} else {
		st.catalogFailed = time.Time{}
	}
	st.mu.Unlock()
	return catalog, order, nil
}

// selectDoubaoModel resolves a public model id (or raw upstream key) and a
// reasoning effort, snapping unsupported efforts to the nearest supported
// level instead of failing the request.
func selectDoubaoModel(catalog map[string]*doubaoModel, modelID, effort string) (*doubaoModel, int, error) {
	model := catalog[modelID]
	if model == nil {
		model = catalog[strings.TrimPrefix(modelID, "doubao-")]
	}
	if model == nil {
		for _, candidate := range catalog {
			if candidate.Key == modelID {
				model = candidate
				break
			}
		}
	}
	if model == nil {
		return nil, 0, &doubaoError{status: 404, code: "unknown_model",
			message: fmt.Sprintf("当前账号没有模型 %s，请重新获取模型列表", modelID)}
	}
	if effort == "" {
		effort = model.DefaultEffort
	}
	if level, ok := model.Levels[effort]; ok {
		return model, level, nil
	}
	want, known := doubaoEffortByName[effort]
	if !known || len(model.Levels) == 0 {
		// Unknown effort spelling: fall back to the model default.
		if level, ok := model.Levels[model.DefaultEffort]; ok {
			return model, level, nil
		}
		return model, 5, nil
	}
	best, bestDiff := 0, 1<<30
	for _, level := range model.Levels {
		diff := level - want
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff {
			best, bestDiff = level, diff
		}
	}
	return model, best, nil
}

func (p *Provider) doubaoListModels(ctx *schemas.BifrostContext) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	snap, err := p.account.doubaoReady(ctx, false)
	if err != nil {
		e := doubaoToBifrostError(err)
		return nil, e
	}
	catalog, order, err := p.account.doubaoCatalog(ctx, snap, false)
	if err != nil {
		return nil, doubaoToBifrostError(err)
	}
	out := &schemas.BifrostListModelsResponse{Data: make([]schemas.Model, 0, len(order))}
	for _, id := range order {
		model := catalog[id]
		entry := schemas.Model{
			ID:   string(schemas.DoubaoWork) + "/" + model.ID,
			Name: schemas.Ptr(model.Name),
		}
		if model.Context > 0 {
			entry.ContextLength = schemas.Ptr(model.Context)
			entry.MaxInputTokens = schemas.Ptr(model.Context)
		}
		if len(model.Levels) > 0 {
			efforts := make([]string, 0, len(model.Levels))
			for effort := range model.Levels {
				efforts = append(efforts, effort)
			}
			sort.Strings(efforts)
			entry.Reasoning = &schemas.ModelReasoning{SupportedEfforts: efforts, DefaultEffort: schemas.Ptr(model.DefaultEffort)}
		}
		out.Data = append(out.Data, entry)
	}
	return out, nil
}
