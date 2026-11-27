package main

import "regexp"

// Tables based on magpie-community/plugins packages/commandcode/index.mjs
// (@magpie-community/opencode-commandcode-auth v0.1.24).

const (
	apiBase      = "https://api.commandcode.ai"
	studioBase   = "https://commandcode.ai"
	providerBase = apiBase + "/provider/v1"
	cliVersion   = "1.72.2"
	// defaultMaxTokens is the CLI's max_tokens when none is asked.
	defaultMaxTokens = 64000
	// maxOutputTokens is the most max_tokens /alpha/generate takes for any model.
	maxOutputTokens = 200000
	// TypeSafe's System One decision model, asked at /provider/v1/systemone.
	jevID        = "typesafe/jev"
	systemOneURL = providerBase + "/systemone"
	systemOneCLI = "1.88.2"
	// noThought is the reasoning an assistant message without any is sent back with.
	noThought = "."
)

type modelSpec struct {
	ID      string
	Name    string
	Context int64
	Images  bool
	Efforts []string
	// Decides marks a decision model (Jev) answered at /systemone.
	Decides bool
}

var (
	offEfforts = []string{"none", "low", "high", "max"}
	eff5       = []string{"low", "medium", "high", "xhigh", "max"}
)

// jevNames is the CLI's resolveSystemOneModel table.
var jevNames = map[string]string{"jev": jevID, "jev-latest": jevID, jevID: jevID, "typesafe-ai/jev": jevID}

var jevModel = modelSpec{ID: jevID, Name: "Jev", Context: 0, Decides: true}

// thinkOff are the models the Provider API turns thinking off for at
// reasoning_effort "off"; "none" asked of them is sent as "off".
var thinkOff = setOf(
	"deepseek/deepseek-v4-pro", "deepseek/deepseek-v4-flash", "deepseek/deepseek-v4-flash-vision-exp",
	"deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash-fast",
)

// reasoningBack are models that want every earlier assistant message's
// reasoning back in reasoning_content; reasoningAskedRE recognizes a 400
// asking the same of another model.
var (
	reasoningBackRE  = regexp.MustCompile(`(?i)^reflection/beam(?:[:-]|$)`)
	reasoningAskedRE = regexp.MustCompile(`(?i)\breasoning_content\b[^"]{0,80}\b(?:missing|required|must be (?:passed|provided|included))|\b(?:missing|required)\b[^"]{0,80}\breasoning_content\b`)
)

// defaultModels is the plan's list when the live list can't be asked.
var defaultModels = []modelSpec{
	{ID: "claude-sonnet-5", Name: "Claude Sonnet 5", Context: 1_000_000, Images: true},
	{ID: "claude-opus-5-5", Name: "Claude Opus 5.5", Context: 1_000_000, Images: true},
	{ID: "gpt-6-sol", Name: "GPT-6 Sol", Context: 1_050_000, Images: true},
	{ID: "deepseek/deepseek-v4-pro", Name: "DeepSeek V4 Pro", Context: 1_000_000, Efforts: offEfforts},
	{ID: "deepseek/deepseek-v4-flash", Name: "DeepSeek V4 Flash", Context: 1_000_000, Efforts: offEfforts},
	{ID: "moonshotai/Kimi-K3", Name: "Kimi K3", Context: 1_000_000, Images: true},
	{ID: "zai-org/GLM-5.3", Name: "GLM-5.3", Context: 1_000_000},
	{ID: "MiniMaxAI/MiniMax-M3", Name: "MiniMax M3", Context: 1_000_000, Images: true},
}

// goModels is the CLI's own table of models the Go plan may use (1.73.0).
// It stands in until Command Code's list is fetched and decorates that list
// with reasoning levels and image support it doesn't state.
var goModels = []modelSpec{
	{ID: "gpt-6-luna", Name: "GPT-6 Luna", Context: 1_050_000, Images: true, Efforts: eff5},
	{ID: "gpt-5.6-luna", Name: "GPT-5.6 Luna", Context: 1_050_000, Images: true, Efforts: eff5},
	{ID: "deepseek/deepseek-v4-pro", Name: "DeepSeek V4 Pro", Context: 1_000_000, Efforts: []string{"high", "max"}},
	{ID: "deepseek/deepseek-v4-flash", Name: "DeepSeek V4 Flash", Context: 1_000_000, Efforts: []string{"high", "max"}},
	{ID: "deepseek/deepseek-v4-flash-vision-exp", Name: "DeepSeek V4 Flash Vision (exp)", Context: 1_000_000, Images: true, Efforts: []string{"high", "max"}},
	{ID: "deepseek/deepseek-v4-flash-fast", Name: "DeepSeek V4 Flash Fast", Context: 1_000_000, Efforts: []string{"low", "high", "max"}},
	{ID: "deepseek/deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Context: 1_000_000, Images: true, Efforts: []string{"low", "high", "max"}},
	{ID: "deepseek/deepseek-v4.1-flash-fast", Name: "DeepSeek V4.1 Flash Fast", Context: 1_000_000, Images: true, Efforts: []string{"low", "high", "max"}},
	{ID: "moonshotai/Kimi-K3", Name: "Kimi K3", Context: 1_000_000, Images: true, Efforts: []string{"low", "high", "max"}},
	{ID: "moonshotai/Kimi-K2.7-Code", Name: "Kimi K2.7 Code", Context: 256_000, Images: true},
	{ID: "moonshotai/Kimi-K2.7-Code-Highspeed", Name: "Kimi K2.7 Code HighSpeed", Context: 262_000, Images: true},
	{ID: "moonshotai/Kimi-K2.6", Name: "Kimi K2.6", Context: 256_000, Images: true},
	{ID: "moonshotai/Kimi-K2.5", Name: "Kimi K2.5", Context: 256_000, Images: true},
	{ID: "z-ai/glm-5.3-flash", Name: "GLM-5.3 Flash", Context: 1_048_576, Images: true, Efforts: []string{"low", "high", "max"}},
	{ID: "z-ai/glm-5.3-flashx", Name: "GLM-5.3 FlashX", Context: 1_000_000, Images: true, Efforts: []string{"low", "high", "max"}},
	{ID: "zai-org/GLM-5.3", Name: "GLM-5.3", Context: 1_000_000, Efforts: []string{"low", "high", "max"}},
	{ID: "zai-org/GLM-5.2", Name: "GLM-5.2", Context: 1_000_000, Efforts: []string{"high", "max"}},
	{ID: "zai-org/GLM-5.2-Fast", Name: "GLM-5.2 Fast", Context: 1_000_000},
	{ID: "zai-org/GLM-5.1", Name: "GLM-5.1", Context: 200_000},
	{ID: "zai-org/GLM-5", Name: "GLM-5", Context: 200_000},
	{ID: "MiniMaxAI/MiniMax-M3", Name: "MiniMax M3", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "high"}},
	{ID: "MiniMaxAI/MiniMax-M2.7", Name: "MiniMax M2.7", Context: 200_000},
	{ID: "MiniMaxAI/MiniMax-M2.5", Name: "MiniMax M2.5", Context: 200_000},
	{ID: "xiaomi/mimo-v2.6-pro", Name: "MiMo V2.6 Pro", Context: 1_048_576, Images: true},
	{ID: "xiaomi/mimo-v2.6-flash", Name: "MiMo V2.6 Flash", Context: 1_048_576, Images: true},
	{ID: "xiaomi/mimo-v2.5-pro", Name: "MiMo V2.5 Pro", Context: 1_000_000},
	{ID: "xiaomi/mimo-v2.5", Name: "MiMo V2.5", Context: 1_000_000, Images: true},
	{ID: "Qwen/Qwen3.8-Omni-Flash", Name: "Qwen 3.8 Omni Flash", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "xhigh"}},
	{ID: "Qwen/Qwen3.8-Max-0902", Name: "Qwen 3.8 Max 0902", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "xhigh"}},
	{ID: "Qwen/Qwen3.8-Max", Name: "Qwen 3.8 Max", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "xhigh"}},
	{ID: "Qwen/Qwen3.8-27B", Name: "Qwen 3.8 27B", Context: 262_144, Images: true, Efforts: []string{"low", "medium", "xhigh"}},
	{ID: "Qwen/Qwen3.8-Flash", Name: "Qwen 3.8 Flash", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "xhigh"}},
	{ID: "Qwen/Qwen3.7-Max", Name: "Qwen 3.7 Max", Context: 1_000_000},
	{ID: "Qwen/Qwen3.7-Plus", Name: "Qwen 3.7 Plus", Context: 1_000_000, Images: true},
	{ID: "Qwen/Qwen3.7-Flash", Name: "Qwen 3.7 Flash", Context: 1_000_000, Images: true},
	{ID: "Qwen/Qwen3.6-Max-Preview", Name: "Qwen 3.6 Max Preview", Context: 200_000},
	{ID: "Qwen/Qwen3.6-Plus", Name: "Qwen 3.6 Plus", Context: 200_000, Images: true},
	{ID: "meituan/LongCat-2.0", Name: "LongCat 2.0", Context: 1_048_576},
	{ID: "stepfun/Step-5-Preview", Name: "Step 5 Preview", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "high"}},
	{ID: "stepfun/Step-3.7-Flash", Name: "Step 3.7 Flash", Context: 256_000, Images: true},
	{ID: "stepfun/Step-3.5-Flash", Name: "Step 3.5 Flash", Context: 262_144},
	{ID: "tencent/hy3-paid", Name: "Tencent Hy3", Context: 262_144},
	{ID: "tencent/hy4-preview", Name: "Tencent Hy4 Preview", Context: 1_048_576, Efforts: []string{"low", "medium", "high"}},
	{ID: "google/gemini-3.6-flash", Name: "Gemini 3.6 Flash", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "high"}},
	{ID: "google/gemini-3.5-flash-lite", Name: "Gemini 3.5 Flash Lite", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "high"}},
	{ID: "nvidia/nemotron-3-ultra-550b-a55b", Name: "Nemotron 3 Ultra", Context: 1_000_000},
	{ID: "thinkingmachines/inkling", Name: "Inkling", Context: 256_000, Images: true},
	{ID: "thinkingmachines/inkling-small", Name: "Inkling Small", Context: 1_000_000, Images: true},
	{ID: "stealth/space-bunny-alpha", Name: "Space Bunny Alpha", Context: 1_000_000, Images: true, Efforts: []string{"low", "medium", "high"}},
	{ID: "stealth/pixel-canary", Name: "Pixel Canary", Context: 262_144, Images: true, Efforts: []string{"low", "medium", "xhigh"}},
	{ID: "poolside/laguna-s-2.1-free", Name: "Laguna S 2.1", Context: 256_000},
	{ID: "inclusionai/ling-3.0-flash-free", Name: "Ling 3.0 Flash", Context: 256_000},
	{ID: "inclusionai/ling-3.0-flash-sante:free", Name: "Ling 3.0 Flash Sante", Context: 262_144},
	{ID: "inclusionai/ling-3.1-flash:free", Name: "Ling 3.1 Flash", Context: 262_144, Efforts: []string{"low", "medium", "high"}},
	{ID: "meta/muse-spark-1.2-contributor", Name: "Muse Spark 1.2 Contributor", Context: 1_048_576, Images: true, Efforts: []string{"low", "medium", "high", "xhigh"}},
	{ID: "meta/muse-spark-1.3-contributor", Name: "Muse Spark 1.3 Contributor", Context: 1_048_576, Images: true, Efforts: []string{"low", "medium", "high", "xhigh"}},
	{ID: "xai/grok-4.5", Name: "Grok 4.5", Context: 500_000, Images: true, Efforts: []string{"low", "medium", "high"}},
}

// Model access per plan, as the CLI's table has it (command-code 1.79.2).
var (
	premiumModels = setOf(
		"claude-sonnet-5", "claude-sonnet-4-6", "claude-fable-5-1", "claude-fable-5",
		"claude-opus-5-5", "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7",
		"claude-haiku-4-5-20251001", "gpt-5.6-terra", "gpt-6-astra", "gpt-6.1-sol",
		"gpt-6-sol", "gpt-5.5", "gpt-5.4", "gpt-5.3-codex", "gpt-5.4-mini",
		"google/gemini-3.5-flash", "google/gemini-3.1-flash-lite", "sakana/fugu-ultra",
		"meta/muse-spark-1.1",
	)
	goBlocked = setOf(
		"meta/muse-spark-1.2", "meta/muse-spark-1.3", "xai/grok-4.6", "xai/grok-4.7",
		"xiaomi/mimo-v2.6-pro-ultraspeed", "google/gemini-3.7-flash", "google/gemini-3.8-flash",
		"gpt-5.6-sol", "claude-sonnet-5-5", "claude-haiku-5-5",
	)
	proBlocked = setOf(
		"claude-fable-5-1", "claude-fable-5", "claude-opus-5-5", "claude-opus-5",
		"claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-opus-4-5-20251101",
		"gpt-6-astra", "gpt-6.1-sol", "sakana/fugu-ultra",
	)
)

type planAccess struct {
	premium bool
	blocked map[string]struct{}
}

// planModels is keyed by the plan's display name (planNames).
var planModels = map[string]planAccess{
	"Go":        {premium: false, blocked: goBlocked},
	"GOAT":      {premium: false},
	"Pro":       {premium: true, blocked: proBlocked},
	"Provider":  {premium: true, blocked: setOf("gpt-6.1-sol")},
	"Max":       {premium: true},
	"Ultra":     {premium: true},
	"Teams Pro": {premium: true},
}

// freeModels are the models the CLI's picker marks FREE.
var freeModels = setOf(
	"stealth/space-bunny-alpha", "stealth/pixel-canary",
	"poolside/laguna-s-2.1-free", "inclusionai/ling-3.0-flash-free",
	"inclusionai/ling-3.0-flash-sante:free", "inclusionai/ling-3.1-flash:free",
	"MiniMaxAI/MiniMax-M3-Free", "minimax/minimax-m3-free",
	"minimax/minimax-m2.7-free", "meituan/LongCat-2.0:free", "tencent/Hy3",
)

func setOf(values ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		out[v] = struct{}{}
	}
	return out
}

func inSet(set map[string]struct{}, value string) bool {
	_, ok := set[value]
	return ok
}

// refuses reports whether the named plan refuses the model; a plan the
// table doesn't know (no plan, or one not read) refuses nothing.
func refuses(plan, id string) bool {
	p, ok := planModels[plan]
	if !ok {
		return false
	}
	return (!p.premium && inSet(premiumModels, id)) || inSet(p.blocked, id)
}

// goRefused are the models of Command Code's list the Go plan is refused.
func goRefused(id string) bool {
	return inSet(premiumModels, id) || inSet(goBlocked, id)
}

func goModelSpec(id string) (modelSpec, bool) {
	for _, m := range goModels {
		if m.ID == id {
			return m, true
		}
	}
	return modelSpec{}, false
}

func defaultModelSpec(id string) (modelSpec, bool) {
	for _, m := range defaultModels {
		if m.ID == id {
			return m, true
		}
	}
	return modelSpec{}, false
}
