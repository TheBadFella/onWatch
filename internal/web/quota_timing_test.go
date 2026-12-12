package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/onllm-dev/onwatch/v2/internal/api"
	"github.com/onllm-dev/onwatch/v2/internal/store"
)

func TestBuildAnthropicCurrent_ResetStatesAndStarterStatus(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	cfg := createTestConfigWithAnthropic()
	h := NewHandler(s, nil, nil, nil, cfg)

	now := time.Now().UTC()
	future5h := now.Add(3 * time.Hour)
	future7d := now.Add(48 * time.Hour)
	past5h := now.Add(-2 * time.Minute)

	// 1. Active five_hour + seven_day from fresh API reading.
	if _, err := s.InsertAnthropicSnapshot(&api.AnthropicSnapshot{
		CapturedAt: now.Add(-1 * time.Minute),
		Quotas: []api.AnthropicQuota{
			{Name: "five_hour", Utilization: 12, ResetsAt: &future5h},
			{Name: "seven_day", Utilization: 35, ResetsAt: &future7d},
		},
	}); err != nil {
		t.Fatalf("insert active snapshot: %v", err)
	}
	if err := s.SetSetting("provider_settings", `{"anthropic":{"auto_start_5h":"on","source_mode":"auto"}}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	nextEligible := future5h
	attempted := now.Add(-2 * time.Hour)
	confirmed := now.Add(-118 * time.Minute)
	if err := s.SetStarterStatus("anthropic", "", store.StarterStatus{
		Quota:       "five_hour",
		Result:      "sent",
		AttemptedAt: &attempted,
		ConfirmedAt: &confirmed,
		Waiting:     "Window is active",
		NextAt:      &nextEligible,
	}); err != nil {
		t.Fatalf("SetStarterStatus: %v", err)
	}

	resp := h.buildAnthropicCurrent()
	quotas, _ := resp["quotas"].([]map[string]interface{})
	if len(quotas) != 2 {
		t.Fatalf("expected 2 quotas, got %d", len(quotas))
	}
	if quotas[0]["resetState"] != "active" {
		t.Fatalf("five_hour resetState = %v, want active", quotas[0]["resetState"])
	}
	if quotas[1]["resetState"] != "active" || quotas[1]["autoResets"] != true {
		t.Fatalf("seven_day = %#v, want resetState=active and autoResets=true", quotas[1])
	}
	statuses, _ := resp["starterStatuses"].([]store.StarterStatus)
	if len(statuses) != 1 || statuses[0].Quota != "five_hour" || statuses[0].ConfirmedAt == nil {
		t.Fatalf("starterStatuses = %#v", statuses)
	}

	// 2. Elapsed deadline (waiting for fresh reading) must clamp to 0 and set resetElapsed + awaiting_reading.
	if _, err := s.InsertAnthropicSnapshot(&api.AnthropicSnapshot{
		CapturedAt: now,
		Quotas: []api.AnthropicQuota{
			{Name: "five_hour", Utilization: 10, ResetsAt: &past5h},
			{Name: "seven_day", Utilization: 35, ResetsAt: &future7d},
		},
	}); err != nil {
		t.Fatalf("insert elapsed snapshot: %v", err)
	}
	resp = h.buildAnthropicCurrent()
	quotas = resp["quotas"].([]map[string]interface{})
	if quotas[0]["resetElapsed"] != true || quotas[0]["timeUntilResetSeconds"] != int64(0) || quotas[0]["resetState"] != "awaiting_reading" {
		t.Fatalf("elapsed five_hour = %#v, want resetElapsed=true, timeUntilResetSeconds=0, resetState=awaiting_reading", quotas[0])
	}

	// 3. Idle five_hour (fresh API reading, utilization=0, resetsAt=nil) -> resetState=idle;
	// seven_day without resetsAt -> resetState=unavailable (never idle).
	if _, err := s.InsertAnthropicSnapshot(&api.AnthropicSnapshot{
		CapturedAt: now.Add(time.Second),
		Quotas: []api.AnthropicQuota{
			{Name: "five_hour", Utilization: 0, ResetsAt: nil},
			{Name: "seven_day", Utilization: 0, ResetsAt: nil},
		},
	}); err != nil {
		t.Fatalf("insert idle snapshot: %v", err)
	}
	resp = h.buildAnthropicCurrent()
	quotas = resp["quotas"].([]map[string]interface{})
	if quotas[0]["resetState"] != "idle" {
		t.Fatalf("idle five_hour resetState = %v, want idle", quotas[0]["resetState"])
	}
	if quotas[1]["resetState"] != "unavailable" {
		t.Fatalf("seven_day without reset resetState = %v, want unavailable", quotas[1]["resetState"])
	}

	// The account endpoint must preserve the default starter without
	// attaching it to an independent profile.
	for _, tc := range []struct {
		query string
		want  bool
	}{{"", true}, {"?account=9001", false}} {
		rr := httptest.NewRecorder()
		h.currentAnthropic(rr, httptest.NewRequest(http.MethodGet, "/api/current"+tc.query, nil))
		var body map[string]interface{}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if _, ok := body["starterStatuses"]; ok != tc.want {
			t.Errorf("starter status for %q = %v", tc.query, ok)
		}
	}

	// 4. Statusline-only source without resetsAt must NOT report idle; and starterStatuses
	// must surface that API polling is off when auto_start_5h is enabled.
	if err := s.SetSetting("provider_settings", `{"anthropic":{"auto_start_5h":"on","source_mode":"statusline"}}`); err != nil {
		t.Fatalf("SetSetting statusline: %v", err)
	}
	if _, err := s.InsertAnthropicSnapshot(&api.AnthropicSnapshot{
		CapturedAt: now.Add(2 * time.Second),
		RawJSON:    `{"_source":"statusline"}`,
		Quotas: []api.AnthropicQuota{
			{Name: "five_hour", Utilization: 0, ResetsAt: nil},
		},
	}); err != nil {
		t.Fatalf("InsertAnthropicSnapshot statusline: %v", err)
	}
	resp = h.buildAnthropicCurrent()
	quotas = resp["quotas"].([]map[string]interface{})
	if quotas[0]["resetState"] != "unavailable" {
		t.Fatalf("statusline five_hour without resetState = %v, want unavailable", quotas[0]["resetState"])
	}
	statuses, _ = resp["starterStatuses"].([]store.StarterStatus)
	if len(statuses) != 1 || statuses[0].Waiting == "" {
		t.Fatalf("expected statusline waiting message in starterStatuses, got %#v", statuses)
	}

	// 5. Stale API reading with utilization=0, resetsAt=nil must NOT report idle.
	sStale, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("store.New stale: %v", err)
	}
	defer sStale.Close()
	hStale := NewHandler(sStale, nil, nil, nil, cfg)
	if _, err := sStale.InsertAnthropicSnapshot(&api.AnthropicSnapshot{
		CapturedAt: now.Add(-45 * time.Minute),
		Quotas: []api.AnthropicQuota{
			{Name: "five_hour", Utilization: 0, ResetsAt: nil},
			{Name: "seven_day", Utilization: 0, ResetsAt: nil},
		},
	}); err != nil {
		t.Fatalf("InsertAnthropicSnapshot stale: %v", err)
	}
	resp = hStale.buildAnthropicCurrent()
	quotas = resp["quotas"].([]map[string]interface{})
	if quotas[0]["isStale"] != true || quotas[0]["resetState"] != "unavailable" {
		t.Fatalf("stale five_hour = %#v, want isStale=true and resetState=unavailable", quotas[0])
	}
}

func TestBuildAntigravityCurrent_TwoAccountsIsolatedTiming(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()
	h := antigravityTestHandler(t, s)

	defaultID := s.DefaultAntigravityAccountID()
	bridgeAcc, err := s.CreateOrRestoreProviderAccount("antigravity", "Bridge Account")
	if err != nil {
		t.Fatalf("create bridge account: %v", err)
	}
	if err := s.UpdateProviderAccountMetadata(bridgeAcc.ID, `{"base_url":"http://127.0.0.1:43117","csrf_token":"tok","expected_email":"bridge@example.com"}`); err != nil {
		t.Fatalf("UpdateProviderAccountMetadata: %v", err)
	}

	now := time.Now().UTC()
	def5h := now.Add(2 * time.Hour)
	defWeekly := now.Add(72 * time.Hour)
	bridge5h := now.Add(-5 * time.Minute) // elapsed -> awaiting reading
	bridgeWeekly := now.Add(120 * time.Hour)

	if _, err := s.InsertAntigravitySnapshot(&api.AntigravitySnapshot{
		CapturedAt: now.Add(-1 * time.Minute),
		Email:      "default@example.com",
		PlanName:   "Google AI Pro",
		Source:     api.AntigravitySourceCLI,
		Models: []api.AntigravityModelQuota{
			{ModelID: "gemini-5h", Label: "Gemini 5h", RemainingFraction: 0.8, RemainingPercent: 80, ResetTime: &def5h},
			{ModelID: "gemini-weekly", Label: "Gemini Weekly", RemainingFraction: 0.9, RemainingPercent: 90, ResetTime: &defWeekly},
			{ModelID: "3p-5h", Label: "Claude + GPT 5h", RemainingFraction: 1.0, RemainingPercent: 100, ResetTime: &def5h},
			{ModelID: "3p-weekly", Label: "Claude + GPT Weekly", RemainingFraction: 0.95, RemainingPercent: 95, ResetTime: &defWeekly},
		},
	}, defaultID); err != nil {
		t.Fatalf("insert default snapshot: %v", err)
	}

	if _, err := s.InsertAntigravitySnapshot(&api.AntigravitySnapshot{
		CapturedAt: now.Add(-2 * time.Minute),
		Email:      "bridge@example.com",
		PlanName:   "Google AI Ultra",
		Source:     api.AntigravitySourceCLI,
		Models: []api.AntigravityModelQuota{
			{ModelID: "gemini-5h", Label: "Gemini 5h", RemainingFraction: 0.5, RemainingPercent: 50, ResetTime: &bridge5h},
			{ModelID: "gemini-weekly", Label: "Gemini Weekly", RemainingFraction: 0.7, RemainingPercent: 70, ResetTime: &bridgeWeekly},
			{ModelID: "3p-5h", Label: "Claude + GPT 5h", RemainingFraction: 0.6, RemainingPercent: 60, ResetTime: nil},
		},
	}, bridgeAcc.ID); err != nil {
		t.Fatalf("insert bridge snapshot: %v", err)
	}

	// Verify /api/antigravity/accounts/usage returns both accounts with isolated timing.
	req := httptest.NewRequest(http.MethodGet, "/api/antigravity/accounts/usage", nil)
	rr := httptest.NewRecorder()
	h.AntigravityAccountsUsage(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var payload struct {
		Accounts []map[string]interface{} `json:"accounts"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	if len(payload.Accounts) != 2 {
		t.Fatalf("expected 2 accounts, got %d", len(payload.Accounts))
	}

	byID := map[int64]map[string]interface{}{}
	for _, acc := range payload.Accounts {
		byID[int64(acc["accountId"].(float64))] = acc
	}
	defPayload := byID[defaultID]
	bridgePayload := byID[bridgeAcc.ID]
	if defPayload == nil || bridgePayload == nil {
		t.Fatalf("missing account in payload: %#v", payload.Accounts)
	}
	if defPayload["email"] != "default@example.com" || bridgePayload["email"] != "bridge@example.com" {
		t.Fatalf("account emails crossed: default=%v bridge=%v", defPayload["email"], bridgePayload["email"])
	}
	if defPayload["ageSeconds"] == nil || bridgePayload["ageSeconds"] == nil {
		t.Fatalf("expected ageSeconds on both Antigravity account payloads")
	}

	// Verify bridge elapsed gemini-5h has resetElapsed=true and timeUntilResetSeconds=0,
	// and missing 3p-5h resetTime stays absent.
	bridgeQuotas := bridgePayload["quotas"].([]interface{})
	var gem5h, thirdParty5h map[string]interface{}
	for _, raw := range bridgeQuotas {
		q := raw.(map[string]interface{})
		if q["modelId"] == "gemini-5h" {
			gem5h = q
		}
		if q["modelId"] == "3p-5h" {
			thirdParty5h = q
		}
	}
	if gem5h == nil || gem5h["resetElapsed"] != true || gem5h["timeUntilResetSeconds"] != float64(0) {
		t.Fatalf("bridge gemini-5h = %#v, want resetElapsed=true and timeUntilResetSeconds=0", gem5h)
	}
	if thirdParty5h == nil {
		t.Fatalf("bridge 3p-5h missing")
	}
	if _, hasReset := thirdParty5h["resetTime"]; hasReset {
		t.Fatalf("missing resetTime must not be fabricated: %#v", thirdParty5h)
	}

	// Empty third account must return its own accountId and empty quotas without leaking account 1.
	emptyAcc, err := s.CreateOrRestoreProviderAccount("antigravity", "Older Bridge")
	if err != nil {
		t.Fatalf("create empty account: %v", err)
	}
	emptyResp, _, hasData := h.buildAntigravityCurrentOK(emptyAcc.ID)
	if hasData || emptyResp["accountId"] != emptyAcc.ID {
		t.Fatalf("empty account = %#v (hasData=%v), want accountId=%d and hasData=false", emptyResp, hasData, emptyAcc.ID)
	}
}

func TestBuildGeminiCurrent_StarterStatus(t *testing.T) {
	s, err := store.New(":memory:")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer s.Close()

	cfg := createTestConfigWithGemini()
	h := NewHandler(s, nil, nil, nil, cfg)

	now := time.Now().UTC()
	if _, err := s.InsertGeminiSnapshot(&api.GeminiSnapshot{
		CapturedAt: now,
		Quotas: []api.GeminiQuota{
			{ModelID: "gemini-2.5-pro", RemainingFraction: 1.0, UsagePercent: 0},
		},
	}); err != nil {
		t.Fatalf("InsertGeminiSnapshot: %v", err)
	}
	if err := s.SetSetting("provider_settings", `{"gemini":{"auto_start_24h":"on"}}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	attempted := now.Add(-10 * time.Minute)
	if err := s.SetStarterStatus("gemini", "", store.StarterStatus{
		Quota:       api.GeminiFamilyPro,
		Result:      "sent",
		AttemptedAt: &attempted,
	}); err != nil {
		t.Fatalf("SetStarterStatus: %v", err)
	}

	resp := h.buildGeminiCurrent()
	statuses, _ := resp["starterStatuses"].([]store.StarterStatus)
	if len(statuses) != 3 {
		t.Fatalf("expected 3 family starterStatuses, got %#v", statuses)
	}
	if statuses[0].Quota != api.GeminiFamilyPro || statuses[0].Result != "sent" {
		t.Fatalf("unexpected pro starterStatus: %+v", statuses[0])
	}
}
