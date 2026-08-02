package tokenforge

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
)

// tokenForgeHandler dispatches non-streaming responses by entry format.
func tokenForgeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	if info.RelayFormat == types.RelayFormatClaude {
		return tokenForgeClaudeHandler(c, resp, info)
	}
	return tokenForgeOpenAIHandler(c, resp, info)
}

// tokenForgeStreamHandler dispatches streaming responses by entry format.
func tokenForgeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	if info.RelayFormat == types.RelayFormatClaude {
		return tokenForgeClaudeStreamHandler(c, resp, info)
	}
	return tokenForgeOpenAIStreamHandler(c, resp, info)
}

// ---- non-streaming ----

func tokenForgeOpenAIHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "upstream response body: %s", responseBody)

	var simpleResponse dto.OpenAITextResponse
	if err := common.Unmarshal(responseBody, &simpleResponse); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if oaiError := simpleResponse.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return nil, types.WithOpenAIError(*oaiError, resp.StatusCode)
	}
	markContentFilter(c, simpleResponse.Choices)

	usage := finalizeUsage(c, info, &simpleResponse.Usage, simpleResponse.Choices, responseBody)

	// Re-serialize with the cost-injected usage so the original body shape is
	// preserved and only usage is replaced.
	var bodyMap map[string]interface{}
	if err := common.Unmarshal(responseBody, &bodyMap); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	bodyMap["usage"] = simpleResponse.Usage
	out, err := common.Marshal(bodyMap)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	service.IOCopyBytesGracefully(c, resp, out)
	return usage, nil
}

func tokenForgeClaudeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "upstream response body: %s", responseBody)

	var simpleResponse dto.OpenAITextResponse
	if err := common.Unmarshal(responseBody, &simpleResponse); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if oaiError := simpleResponse.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return nil, types.WithOpenAIError(*oaiError, resp.StatusCode)
	}
	markContentFilter(c, simpleResponse.Choices)

	usage := finalizeUsage(c, info, &simpleResponse.Usage, simpleResponse.Choices, responseBody)

	// ResponseOpenAI2Claude builds ClaudeUsage via buildClaudeUsageFromOpenAIUsage,
	// which propagates Cost/Currency from the OpenAI usage we just injected.
	claudeResp := service.ResponseOpenAI2Claude(&simpleResponse, info)
	claudeRespStr, err := common.Marshal(claudeResp)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	service.IOCopyBytesGracefully(c, resp, claudeRespStr)
	return usage, nil
}

// ---- streaming ----

func tokenForgeOpenAIStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	model := info.UpstreamModelName
	var responseId string
	var createAt int64
	var systemFingerprint string
	var containStreamUsage bool
	var responseTextBuilder strings.Builder
	var toolCount int
	usage := &dto.Usage{}
	var lastStreamData string

	// Hold-one-behind: forward the previous frame verbatim, keep the latest to
	// process after the stream ends (so we can inject cost into the final usage).
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if lastStreamData != "" {
			if err := helper.StringData(c, lastStreamData); err != nil {
				common.SysLog("error forwarding stream frame: " + err.Error())
				sr.Error(err)
			}
		}
		if len(data) > 0 {
			lastStreamData = data
			if err := trackStreamText(info.RelayMode, data, &responseTextBuilder, &toolCount); err != nil {
				logger.LogError(c, "error processing stream token data: "+err.Error())
				sr.Error(err)
			}
		}
	})

	responseId, createAt, systemFingerprint, model, usage, containStreamUsage = parseLastStreamFrame(
		lastStreamData, responseId, createAt, systemFingerprint, model, usage)

	if !containStreamUsage {
		usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens += toolCount * 7
	}

	applyTokenForgeUsagePostProcessing(info, usage, common.StringToByteSlice(lastStreamData))
	injectCost(c, info, usage)

	// Decide whether the last frame should be forwarded to the client:
	// - If the client asked for usage (ShouldIncludeUsage) or the last frame
	//   carries content (not a usage-only frame), forward it.
	// - Otherwise (no usage requested and the frame is usage-only), suppress it
	//   to avoid leaking a usage frame the client did not ask for. Mirrors the
	//   openai adaptor's shouldSendLastResp behavior.
	shouldSendLast := true
	if containStreamUsage && !info.ShouldIncludeUsage {
		var lastResp dto.ChatCompletionsStreamResponse
		if err := common.Unmarshal(common.StringToByteSlice(lastStreamData), &lastResp); err == nil {
			hasContent := false
			for _, choice := range lastResp.Choices {
				if choice.Delta.GetContentString() != "" || choice.Delta.GetReasoningContent() != "" {
					hasContent = true
					break
				}
			}
			if !hasContent {
				shouldSendLast = false
			}
		}
	}

	if shouldSendLast && containStreamUsage {
		// Rewrite the final frame's usage with the cost-injected value, preserving
		// any other fields the upstream may have included.
		var frameMap map[string]interface{}
		if err := common.Unmarshal(common.StringToByteSlice(lastStreamData), &frameMap); err == nil {
			frameMap["usage"] = *usage
			if out, mErr := common.Marshal(frameMap); mErr == nil {
				_ = helper.StringData(c, string(out))
			} else {
				_ = helper.StringData(c, lastStreamData)
			}
		} else {
			_ = helper.StringData(c, lastStreamData)
		}
	} else if shouldSendLast {
		// No upstream usage in the last frame; forward it as-is, then optionally
		// synthesize a standalone usage chunk when the client requested usage.
		if lastStreamData != "" {
			_ = helper.StringData(c, lastStreamData)
		}
		if info.ShouldIncludeUsage {
			final := helper.GenerateFinalUsageResponse(responseId, createAt, model, *usage)
			final.SetSystemFingerprint(systemFingerprint)
			_ = helper.ObjectData(c, final)
		}
	} else if lastStreamData != "" && !containStreamUsage {
		// shouldSendLast=false only applies when the last frame is usage-only;
		// a frame without usage but with content must always be forwarded.
		_ = helper.StringData(c, lastStreamData)
	}
	helper.Done(c)
	return usage, nil
}

func tokenForgeClaudeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	model := info.UpstreamModelName
	var responseId string
	var createAt int64
	var systemFingerprint string
	var containStreamUsage bool
	var responseTextBuilder strings.Builder
	var toolCount int
	usage := &dto.Usage{}
	var lastStreamData string

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if lastStreamData != "" {
			if err := sendClaudeStreamFrame(c, info, lastStreamData); err != nil {
				common.SysLog("error converting stream frame to claude: " + err.Error())
				sr.Error(err)
			}
		}
		if len(data) > 0 {
			lastStreamData = data
			if err := trackStreamText(info.RelayMode, data, &responseTextBuilder, &toolCount); err != nil {
				logger.LogError(c, "error processing stream token data: "+err.Error())
				sr.Error(err)
			}
		}
	})

	responseId, createAt, systemFingerprint, model, usage, containStreamUsage = parseLastStreamFrame(
		lastStreamData, responseId, createAt, systemFingerprint, model, usage)

	if !containStreamUsage {
		usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens += toolCount * 7
	}

	applyTokenForgeUsagePostProcessing(info, usage, common.StringToByteSlice(lastStreamData))
	injectCost(c, info, usage)

	// Drive the Claude streaming state machine with the final OpenAI frame.
	// Override the upstream usage with the cost-injected one so the emitted
	// message_delta carries cost/currency. StreamResponseOpenAI2Claude prefers
	// openAIResponse.Usage over info.ClaudeConvertInfo.Usage, so the cost must
	// live on lastResp.Usage (propagated via buildClaudeUsageFromOpenAIUsage).
	info.ClaudeConvertInfo.Usage = usage
	if lastStreamData != "" {
		var lastResp dto.ChatCompletionsStreamResponse
		if err := common.Unmarshal(common.StringToByteSlice(lastStreamData), &lastResp); err == nil {
			lastResp.Usage = usage
			claudeResponses := service.StreamResponseOpenAI2Claude(&lastResp, info)
			for _, r := range claudeResponses {
				_ = helper.ClaudeData(c, *r)
			}
			info.ClaudeConvertInfo.Done = true
		}
	}
	return usage, nil
}

// ---- helpers ----

// finalizeUsage mutates the response usage in place: estimates when the upstream
// returned none, normalizes cache tokens, and injects the TokenForge cost.
// Returns the (pointing-to-response) usage so callers can return it for billing.
func finalizeUsage(c *gin.Context, info *relaycommon.RelayInfo, respUsage *dto.Usage, choices []dto.OpenAITextResponseChoice, body []byte) *dto.Usage {
	usage := respUsage
	if usage.PromptTokens == 0 {
		completionTokens := usage.CompletionTokens
		if completionTokens == 0 {
			for _, choice := range choices {
				completionTokens += service.CountTextToken(choice.Message.StringContent()+choice.Message.GetReasoningContent(), info.UpstreamModelName)
			}
		}
		*usage = dto.Usage{
			PromptTokens:     info.GetEstimatePromptTokens(),
			CompletionTokens: completionTokens,
			TotalTokens:      info.GetEstimatePromptTokens() + completionTokens,
		}
	}
	applyTokenForgeUsagePostProcessing(info, usage, body)
	injectCost(c, info, usage)
	return usage
}

func markContentFilter(c *gin.Context, choices []dto.OpenAITextResponseChoice) {
	for _, choice := range choices {
		if choice.FinishReason == constant.FinishReasonContentFilter {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
			break
		}
	}
}

func parseLastStreamFrame(lastStreamData string, responseId string, createAt int64,
	systemFingerprint string, model string, usage *dto.Usage) (string, int64, string, string, *dto.Usage, bool) {
	if lastStreamData == "" {
		return responseId, createAt, systemFingerprint, model, usage, false
	}
	var lastResp dto.ChatCompletionsStreamResponse
	if err := common.Unmarshal(common.StringToByteSlice(lastStreamData), &lastResp); err != nil {
		return responseId, createAt, systemFingerprint, model, usage, false
	}
	if lastResp.Id != "" {
		responseId = lastResp.Id
	}
	if lastResp.Created != 0 {
		createAt = lastResp.Created
	}
	if fp := lastResp.GetSystemFingerprint(); fp != "" {
		systemFingerprint = fp
	}
	if lastResp.Model != "" {
		model = lastResp.Model
	}
	containStreamUsage := false
	if service.ValidUsage(lastResp.Usage) {
		containStreamUsage = true
		usage = lastResp.Usage
	}
	return responseId, createAt, systemFingerprint, model, usage, containStreamUsage
}

// sendClaudeStreamFrame converts an OpenAI stream frame to Claude format and
// streams it to the client, mirroring the openai adaptor's handleClaudeFormat.
func sendClaudeStreamFrame(c *gin.Context, info *relaycommon.RelayInfo, data string) error {
	var streamResponse dto.ChatCompletionsStreamResponse
	if err := common.Unmarshal(common.StringToByteSlice(data), &streamResponse); err != nil {
		return err
	}
	if streamResponse.Usage != nil {
		info.ClaudeConvertInfo.Usage = streamResponse.Usage
	}
	claudeResponses := service.StreamResponseOpenAI2Claude(&streamResponse, info)
	for _, resp := range claudeResponses {
		_ = helper.ClaudeData(c, *resp)
	}
	return nil
}

func trackStreamText(relayMode int, data string, responseTextBuilder *strings.Builder, toolCount *int) error {
	if relayMode != relayconstant.RelayModeChatCompletions {
		return nil
	}
	var streamResponse dto.ChatCompletionsStreamResponse
	if err := common.UnmarshalJsonStr(data, &streamResponse); err != nil {
		return err
	}
	for _, choice := range streamResponse.Choices {
		responseTextBuilder.WriteString(choice.Delta.GetContentString())
		responseTextBuilder.WriteString(choice.Delta.GetReasoningContent())
		if choice.Delta.ToolCalls != nil {
			if len(choice.Delta.ToolCalls) > *toolCount {
				*toolCount = len(choice.Delta.ToolCalls)
			}
			for _, tool := range choice.Delta.ToolCalls {
				responseTextBuilder.WriteString(tool.Function.Name)
				responseTextBuilder.WriteString(tool.Function.Arguments)
			}
		}
	}
	return nil
}

// applyTokenForgeUsagePostProcessing normalizes cache token placement so the
// cache ratio applies during billing. TokenForge upstreams (e.g. AIMA3) may
// report cache hits at the non-standard top-level usage.cached_tokens.
func applyTokenForgeUsagePostProcessing(info *relaycommon.RelayInfo, usage *dto.Usage, responseBody []byte) {
	if info == nil || usage == nil {
		return
	}
	if usage.PromptTokensDetails.CachedTokens != 0 {
		return
	}
	if cachedTokens, ok := extractCachedTokensFromBody(responseBody); ok {
		usage.PromptTokensDetails.CachedTokens = cachedTokens
	}
}

// extractCachedTokensFromBody recovers cache hit tokens from common non-standard
// locations: usage.cached_tokens and usage.prompt_cache_hit_tokens.
func extractCachedTokensFromBody(body []byte) (int, bool) {
	if len(body) == 0 {
		return 0, false
	}
	var payload struct {
		Usage struct {
			CachedTokens         *int `json:"cached_tokens"`
			PromptCacheHitTokens *int `json:"prompt_cache_hit_tokens"`
		} `json:"usage"`
	}
	if err := common.Unmarshal(body, &payload); err != nil {
		return 0, false
	}
	if payload.Usage.CachedTokens != nil {
		return *payload.Usage.CachedTokens, true
	}
	if payload.Usage.PromptCacheHitTokens != nil {
		return *payload.Usage.PromptCacheHitTokens, true
	}
	return 0, false
}

// injectCost computes the exact customer-facing charge from the same Quota that
// PostTextConsumeQuota will settle, and writes it onto the usage object.
func injectCost(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage) {
	if usage == nil {
		return
	}
	usage.Cost = service.CalculateUsageCost(c, info, usage)
	usage.Currency = CostCurrency
}
