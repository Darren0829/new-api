package tokenforge

var ModelList = []string{
	"gpt-4o", "gpt-4o-mini",
	"gpt-4.1", "gpt-4.1-mini", "gpt-4.1-nano",
	"gpt-5", "gpt-5-mini",
	"o3", "o3-mini", "o4-mini",
	"claude-sonnet-4-5", "claude-opus-4-8",
	"glm-4.6", "glm-4.6-air",
	"deepseek-chat", "deepseek-reasoner",
}

var ChannelName = "tokenforge"

// CostCurrency is the customer-facing currency returned in usage.cost.
// TokenForge currently only verifies USD; keep fixed until multi-currency is needed.
const CostCurrency = "USD"
