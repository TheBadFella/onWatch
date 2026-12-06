package agent

import (
	"context"
	"time"

	"github.com/onllm-dev/onwatch/v2/internal/api"
	"github.com/onllm-dev/onwatch/v2/internal/notify"
)

const geminiStarterWindow = 24 * time.Hour
const geminiStarterRetry = 30 * time.Minute

// SetAutoStart24hCheck reads the Gemini auto-start toggle on each successful poll.
func (a *GeminiAgent) SetAutoStart24hCheck(enabled func() bool) {
	a.autoStart24hEnabled = enabled
}

func (a *GeminiAgent) maybeStartIdleWindows(ctx context.Context, quotas []api.GeminiQuota, now time.Time) {
	if a.autoStart24hEnabled == nil || !a.autoStart24hEnabled() || ctx.Err() != nil {
		return
	}
	if a.startWindow == nil && a.client != nil {
		a.startWindow = a.client.StartWindow
	}
	if a.startWindow == nil {
		return
	}

	type familyState struct {
		modelID   string
		resetTime *time.Time
		maxUsage  float64
	}
	byFamily := make(map[string]*familyState)
	order := []string{api.GeminiFamilyPro, api.GeminiFamilyFlash, api.GeminiFamilyFlashLite}

	for _, q := range quotas {
		family := api.GeminiModelFamily(q.ModelID)
		if family == "" {
			continue
		}
		st := byFamily[family]
		if st == nil {
			st = &familyState{modelID: q.ModelID}
			byFamily[family] = st
		}
		if q.UsagePercent > st.maxUsage {
			st.maxUsage = q.UsagePercent
		}
		if q.ResetTime != nil && (st.resetTime == nil || q.ResetTime.Before(*st.resetTime)) {
			t := *q.ResetTime
			st.resetTime = &t
		}
	}

	const provider = "gemini"
	for _, family := range order {
		st := byFamily[family]
		if st == nil || ctx.Err() != nil {
			continue
		}
		wait := func(reason string, next time.Time) {
			recordStarterWait(a.store, a.logger, provider, "", family, reason, next)
		}

		if st.resetTime != nil && st.resetTime.After(now) {
			observeStarterWindow(a.store, a.logger, provider, "", family, now, *st.resetTime, geminiStarterWindow)
			wait("Window is active", *st.resetTime)
			continue
		}
		if st.resetTime == nil && st.maxUsage > 0 {
			wait("Waiting for quota data", time.Time{})
			continue
		}

		if allowed, next := starterSchedule(configuredStarterSchedule(a.store, provider, ""), now.In(time.Local)); !allowed {
			wait(scheduleWaitReason(next), next)
			continue
		}

		reservedUntil := now.Add(geminiStarterWindow)
		claimed, err := a.store.ClaimGeminiStarter(ctx, family, now, reservedUntil)
		if err != nil {
			a.logger.Error("Failed to reserve Gemini starter attempt", "family", family, "error", err)
			continue
		}
		if !claimed {
			retry, _ := a.store.GeminiStarterRetryAt(family)
			wait("Starter cooldown", retry)
			continue
		}

		event := notify.StarterEvent{Provider: provider, QuotaKey: family}
		if err := a.startWindow(ctx, st.modelID); err != nil {
			if ctx.Err() != nil {
				return
			}
			event.Detail = err.Error()
			a.logger.Warn("Gemini starter prompt failed", "family", family, "model", st.modelID, "error", err)
			retry := now.Add(geminiStarterRetry)
			if err := a.store.SetGeminiStarterRetry(ctx, family, reservedUntil, retry); err != nil {
				a.logger.Error("Failed to record Gemini starter retry", "family", family, "error", err)
			}
			recordStarterAttempt(a.store, a.logger, provider, "", family, "failed", now, retry)
		} else {
			event.Success = true
			a.logger.Info("Gemini starter prompt completed", "family", family, "model", st.modelID)
			recordStarterAttempt(a.store, a.logger, provider, "", family, "sent", now, reservedUntil)
		}
		if a.notifier != nil {
			a.notifier.SendStarterEvent(event)
		}
	}
}
