package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/onllm-dev/onwatch/v2/internal/api"
	"github.com/onllm-dev/onwatch/v2/internal/store"
)

func TestGeminiStarterAfterSuccessfulPollAndConfirmation(t *testing.T) {
	db, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer db.Close()

	a := NewGeminiAgent(nil, db, nil, time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	a.SetAutoStart24hCheck(func() bool { return true })
	var calls []string
	a.startWindow = func(_ context.Context, modelID string) error {
		calls = append(calls, modelID)
		return nil
	}

	now := time.Now().UTC().Truncate(time.Second)
	idle := []api.GeminiQuota{
		{ModelID: "gemini-2.5-pro", RemainingFraction: 1.0, UsagePercent: 0, ResetTime: nil},
		{ModelID: "gemini-2.5-flash", RemainingFraction: 0.9, UsagePercent: 10, ResetTime: ptrTime(now.Add(20 * time.Hour))},
	}

	ctx := context.Background()
	a.maybeStartIdleWindows(ctx, idle, now)
	a.maybeStartIdleWindows(ctx, idle, now.Add(time.Minute))
	if len(calls) != 1 || calls[0] != "gemini-2.5-pro" {
		t.Fatalf("expected exactly 1 starter call for gemini-2.5-pro, got %v", calls)
	}

	status, err := db.GetStarterStatus("gemini", "", api.GeminiFamilyPro)
	if err != nil {
		t.Fatalf("GetStarterStatus: %v", err)
	}
	if status.Result != "sent" || status.AttemptedAt == nil || status.ConfirmedAt != nil {
		t.Fatalf("unexpected status after send: %+v", status)
	}

	// Simulate daemon restart and a later quota poll that observes the opened 24h window.
	restarted := NewGeminiAgent(nil, db, nil, time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	restarted.SetAutoStart24hCheck(func() bool { return true })
	restarted.startWindow = func(_ context.Context, modelID string) error {
		calls = append(calls, modelID)
		return nil
	}

	observed := status.AttemptedAt.Add(2 * time.Minute)
	reset := status.AttemptedAt.Add(geminiStarterWindow)
	active := []api.GeminiQuota{
		{ModelID: "gemini-2.5-pro", RemainingFraction: 0.99, UsagePercent: 1, ResetTime: &reset},
	}
	restarted.maybeStartIdleWindows(ctx, active, observed)
	if len(calls) != 1 {
		t.Fatalf("restart must not resend starter, got %v", calls)
	}
	confirmed, err := db.GetStarterStatus("gemini", "", api.GeminiFamilyPro)
	if err != nil {
		t.Fatalf("GetStarterStatus confirmed: %v", err)
	}
	if confirmed.ConfirmedAt == nil || !confirmed.ConfirmedAt.Equal(observed) {
		t.Fatalf("expected ConfirmedAt=%v, got %+v", observed, confirmed)
	}
}

func TestGeminiStarterRetryAndSchedule(t *testing.T) {
	db, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer db.Close()

	a := NewGeminiAgent(nil, db, nil, time.Minute, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	a.SetAutoStart24hCheck(func() bool { return true })
	shouldFail := true
	calls := 0
	a.startWindow = func(_ context.Context, _ string) error {
		calls++
		if shouldFail {
			return errors.New("cli failed")
		}
		return nil
	}

	now := time.Now().UTC().Truncate(time.Second)
	idle := []api.GeminiQuota{
		{ModelID: "gemini-2.5-pro", RemainingFraction: 1.0, UsagePercent: 0, ResetTime: nil},
	}
	ctx := context.Background()
	a.maybeStartIdleWindows(ctx, idle, now)
	a.maybeStartIdleWindows(ctx, idle, now.Add(geminiStarterRetry-time.Second))
	if calls != 1 {
		t.Fatalf("expected 1 call before retry cooldown expires, got %d", calls)
	}

	shouldFail = false
	retryAt := now.Add(geminiStarterRetry)
	a.maybeStartIdleWindows(ctx, idle, retryAt)
	a.maybeStartIdleWindows(ctx, idle, retryAt.Add(geminiStarterWindow-time.Second))
	if calls != 2 {
		t.Fatalf("expected 2nd call at retryAt and none before 24h window elapses, got %d", calls)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
