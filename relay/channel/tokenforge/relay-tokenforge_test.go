package tokenforge

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"

	"github.com/stretchr/testify/require"
)

func TestExtractCachedTokensFromBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
		ok   bool
	}{
		{
			name: "top-level cached_tokens (AIMA3/TokenForge style)",
			body: `{"usage":{"prompt_tokens":3202,"completion_tokens":18,"cached_tokens":3200}}`,
			want: 3200,
			ok:   true,
		},
		{
			name: "prompt_cache_hit_tokens",
			body: `{"usage":{"prompt_tokens":10,"prompt_cache_hit_tokens":7}}`,
			want: 7,
			ok:   true,
		},
		{
			name: "no cache field",
			body: `{"usage":{"prompt_tokens":10,"completion_tokens":1}}`,
			want: 0,
			ok:   false,
		},
		{
			name: "empty body",
			body: ``,
			want: 0,
			ok:   false,
		},
		{
			name: "invalid json",
			body: `not json`,
			want: 0,
			ok:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractCachedTokensFromBody(common.StringToByteSlice(tc.body))
			require.Equal(t, tc.ok, ok)
			if ok {
				require.Equal(t, tc.want, got)
			}
		})
	}
}

// TestApplyTokenForgeUsagePostProcessing guarantees that TokenForge-style
// top-level cached_tokens are normalized into the standard CachedTokens slot
// so the cache ratio applies during billing — without this, cost would be
// over-charged on cache-hit requests.
func TestApplyTokenForgeUsagePostProcessing(t *testing.T) {
	info := &relaycommon.RelayInfo{OriginModelName: "gpt-4o-mini"}

	t.Run("normalizes top-level cached_tokens", func(t *testing.T) {
		usage := &dto.Usage{PromptTokens: 3202, CompletionTokens: 18}
		body := common.StringToByteSlice(`{"usage":{"prompt_tokens":3202,"completion_tokens":18,"cached_tokens":3200}}`)
		applyTokenForgeUsagePostProcessing(info, usage, body)
		require.Equal(t, 3200, usage.PromptTokensDetails.CachedTokens)
	})

	t.Run("does not overwrite existing standard cached_tokens", func(t *testing.T) {
		usage := &dto.Usage{
			PromptTokens: 3202,
			PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 5},
		}
		body := common.StringToByteSlice(`{"usage":{"cached_tokens":3200}}`)
		applyTokenForgeUsagePostProcessing(info, usage, body)
		require.Equal(t, 5, usage.PromptTokensDetails.CachedTokens)
	})

	t.Run("no cache info leaves it zero", func(t *testing.T) {
		usage := &dto.Usage{PromptTokens: 10, CompletionTokens: 1}
		applyTokenForgeUsagePostProcessing(info, usage, []byte(`{"usage":{"prompt_tokens":10}}`))
		require.Equal(t, 0, usage.PromptTokensDetails.CachedTokens)
	})
}
