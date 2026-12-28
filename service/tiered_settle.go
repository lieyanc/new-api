package service

import (
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

// TieredResultWrapper wraps billingexpr.TieredResult for use at the service layer.
type TieredResultWrapper = billingexpr.TieredResult

// cachedMediaOverlap returns only intersections supported by the upstream
// breakdown. Invalid detail must never create independently billable img_cr.
func cachedMediaOverlap(usage *dto.Usage) (image, audio int) {
	d := usage.PromptTokensDetails
	parts := d.CachedTokensDetails
	if parts == nil || d.CachedTokens < 0 || d.CachedTokens > usage.PromptTokens {
		return 0, 0
	}
	left := d.CachedTokens
	for _, n := range []*int{parts.ImageTokens, parts.AudioTokens, parts.TextTokens} {
		if n != nil {
			if *n < 0 || *n > left {
				return 0, 0
			}
			left -= *n
		}
	}
	uncached := usage.PromptTokens - d.CachedTokens
	if parts.ImageTokens != nil {
		image = *parts.ImageTokens
		if image > d.ImageTokens || d.ImageTokens-image > uncached {
			return 0, 0
		}
		uncached -= d.ImageTokens - image
	}
	if parts.AudioTokens != nil {
		audio = *parts.AudioTokens
		if audio > d.AudioTokens || d.AudioTokens-audio > uncached {
			return 0, 0
		}
	}
	if parts.TextTokens != nil && d.TextTokens > 0 && *parts.TextTokens > d.TextTokens {
		return 0, 0
	}
	return image, audio
}

// BuildTieredTokenParams constructs billingexpr.TokenParams from a dto.Usage,
// normalizing P and C so they mean "tokens not separately priced by the
// expression". Sub-categories (cache, image, audio) are only subtracted
// when the expression references them via their own variable.
//
// GPT-format APIs report prompt_tokens / completion_tokens as totals that
// include all sub-categories (cache, image, audio). Claude-format APIs
// report them as text-only. This function normalizes to text-only when
// sub-categories are separately priced.
func BuildTieredTokenParams(usage *dto.Usage, isClaudeUsageSemantic bool, usedVars map[string]bool) billingexpr.TokenParams {
	p := float64(usage.PromptTokens)
	c := float64(usage.CompletionTokens)
	cr := float64(usage.PromptTokensDetails.CachedTokens)
	cc := float64(usage.PromptTokensDetails.CachedCreationTokens)
	cc1h := float64(0)
	cc12h := float64(0)

	if usage.UsageSemantic == "anthropic" {
		cc1h = float64(usage.ClaudeCacheCreation1hTokens)
		cc = float64(usage.ClaudeCacheCreation5mTokens)
	} else if !isClaudeUsageSemantic {
		total, long := usage.PromptTokensDetails.CacheWriteSplit()
		cc = float64(total)
		if usedVars["cc12h"] {
			cc12h = float64(long)
			cc -= cc12h
		}
	}

	img := float64(usage.PromptTokensDetails.ImageTokens)
	imgCR := float64(0)
	ai := float64(usage.PromptTokensDetails.AudioTokens)
	if !isClaudeUsageSemantic && (usedVars["img_cr"] || usedVars["cr"]) {
		cachedImage, cachedAudio := cachedMediaOverlap(usage)
		if usedVars["img_cr"] {
			imgCR = float64(cachedImage)
			cr -= imgCR
			img -= imgCR
		} else if usedVars["img"] {
			// Legacy prices assign cached images to cr, never both cr and img.
			img -= float64(cachedImage)
		}
		if usedVars["cr"] && usedVars["ai"] {
			ai -= float64(cachedAudio)
		}
	}
	imgO := float64(usage.CompletionTokenDetails.ImageTokens)
	ao := float64(usage.CompletionTokenDetails.AudioTokens)

	// len = total input context length for tier condition evaluation.
	// Non-Claude: prompt_tokens already includes everything.
	// Claude: input_tokens is text-only, so add cache read + cache creation.
	inputLen := p
	if isClaudeUsageSemantic {
		inputLen = p + cr + cc + cc1h
	}

	if !isClaudeUsageSemantic {
		// Some providers omit overlap details or return inconsistent
		// subtotals. A category cannot consume more than the remaining total.
		take := func(total *float64, amount float64) float64 {
			n := max(0, min(*total, amount))
			*total -= n
			return n
		}
		imgCR = take(&p, imgCR)
		if usedVars["cr"] {
			cr = take(&p, cr)
		}
		cc12h = take(&p, cc12h)
		if usedVars["cc"] {
			cc = take(&p, cc)
		}
		if usedVars["img"] {
			img = take(&p, img)
		}
		if usedVars["ai"] {
			ai = take(&p, ai)
		}
		if usedVars["img_o"] {
			imgO = take(&c, imgO)
		}
		if usedVars["ao"] {
			ao = take(&c, ao)
		}
	}

	if p < 0 {
		p = 0
	}
	if c < 0 {
		c = 0
	}

	return billingexpr.TokenParams{
		P:     p,
		C:     c,
		Len:   inputLen,
		CR:    cr,
		CC:    cc,
		CC1h:  cc1h,
		CC12h: cc12h,
		Img:   img,
		ImgCR: imgCR,
		ImgO:  imgO,
		AI:    ai,
		AO:    ao,
	}
}

// TryTieredSettle checks if the request uses tiered_expr billing and, if so,
// computes the actual quota using the frozen BillingSnapshot. Returns:
//   - ok=true, quota, result  when tiered billing applies
//   - ok=false, 0, nil        when it doesn't (caller should fall through to existing logic)
func TryTieredSettle(relayInfo *relaycommon.RelayInfo, params billingexpr.TokenParams) (ok bool, quota int, result *billingexpr.TieredResult) {
	snap := relayInfo.TieredBillingSnapshot
	if snap == nil || snap.BillingMode != "tiered_expr" {
		return false, 0, nil
	}

	requestInput := billingexpr.RequestInput{}
	if relayInfo.BillingRequestInput != nil {
		requestInput = *relayInfo.BillingRequestInput
	}

	tr, err := billingexpr.ComputeTieredQuotaWithRequest(snap, params, requestInput)
	if err != nil {
		quota = relayInfo.FinalPreConsumedQuota
		if quota <= 0 {
			quota = snap.EstimatedQuotaAfterGroup
		}
		return true, quota, nil
	}

	return true, tr.ActualQuotaAfterGroup, &tr
}
