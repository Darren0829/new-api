package service

import (
	"math"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestCalculateUsageCostMatchesSettledQuota is the core precision invariant
// for the TokenForge cost feature: the customer-facing USD cost must be exactly
// the settled Quota divided by QuotaPerUnit, i.e. cost * QuotaPerUnit rounds
// back to the same Quota that PostTextConsumeQuota would charge.
func TestCalculateUsageCostMatchesSettledQuota(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name      string
		usage     *dto.Usage
		priceData types.PriceData
	}{
		{
			name: "plain tokens",
			usage: &dto.Usage{
				PromptTokens:     3202,
				CompletionTokens: 18,
				TotalTokens:      3220,
			},
			priceData: types.PriceData{
				ModelRatio:      2,
				CompletionRatio: 1,
				GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
			},
		},
		{
			name: "cached tokens apply cache ratio",
			usage: &dto.Usage{
				PromptTokens:     3202,
				CompletionTokens: 18,
				TotalTokens:      3220,
				PromptTokensDetails: dto.InputTokenDetails{
					CachedTokens: 3200,
				},
			},
			priceData: types.PriceData{
				ModelRatio:      2,
				CompletionRatio: 1,
				CacheRatio:      0.1,
				GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
			},
		},
		{
			name: "group ratio scales final charge",
			usage: &dto.Usage{
				PromptTokens:     100,
				CompletionTokens: 50,
				TotalTokens:      150,
			},
			priceData: types.PriceData{
				ModelRatio:      1,
				CompletionRatio: 1,
				GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1.5},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			relayInfo := &relaycommon.RelayInfo{
				OriginModelName: "gpt-4o-mini",
				PriceData:       tc.priceData,
				StartTime:       time.Now(),
			}

			summary := CalculateTextQuotaSummary(ctx, relayInfo, tc.usage)
			cost := CalculateUsageCost(ctx, relayInfo, tc.usage)

			// cost = Quota / QuotaPerUnit, so cost * QuotaPerUnit must round back
			// to the same integer Quota that billing settles.
			roundTrip := int(math.Round(cost * common.QuotaPerUnit))
			require.Equal(t, summary.Quota, roundTrip,
				"cost %v did not round-trip to settled quota %d", cost, summary.Quota)
			require.GreaterOrEqual(t, summary.Quota, 0)
		})
	}
}

// TestCalculateUsageCostScalesWithGroupRatio proves the cost reflects the final
// billed amount (including group ratio), not just raw token counts: doubling
// the group ratio must double the cost.
func TestCalculateUsageCostScalesWithGroupRatio(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)

	usage := &dto.Usage{
		PromptTokens:     1000,
		CompletionTokens: 200,
		TotalTokens:      1200,
	}

	base := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o-mini",
		PriceData: types.PriceData{
			ModelRatio:      1,
			CompletionRatio: 1,
			GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
		},
		StartTime: time.Now(),
	}
	doubled := &relaycommon.RelayInfo{
		OriginModelName: "gpt-4o-mini",
		PriceData: types.PriceData{
			ModelRatio:      1,
			CompletionRatio: 1,
			GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 2},
		},
		StartTime: time.Now(),
	}

	costBase := CalculateUsageCost(ctx, base, usage)
	costDoubled := CalculateUsageCost(ctx, doubled, usage)
	require.Greater(t, costBase, 0.0)
	// Allow for integer rounding of Quota; the relationship must hold within 1 quota unit.
	require.InDelta(t, costBase*2, costDoubled, 2.0/common.QuotaPerUnit)
}
