package notify

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/onllm-dev/onwatch/v2/internal/store"
)

// NotificationEngine evaluates quota statuses and sends alerts via email and push.
type NotificationEngine struct {
	store               *store.Store
	logger              *slog.Logger
	mailer              *SMTPMailer
	pushSender          *PushSender
	webhookSender       *WebhookSender
	vapidPublicKey      string
	mu                  sync.RWMutex
	starterNotifyMu     sync.Mutex
	cfg                 NotificationConfig
	encryptionKey       string // current hex-encoded key for decrypting SMTP passwords
	legacyEncryptionKey string // fallback hex-encoded key for legacy SMTP password migration

	// now is overridable in tests so cooldown behaviour is deterministic.
	now func() time.Time

	// exhausted records, per provider and account-scoped quota key, whether the
	// latest reading was at 100%. Guarded by mu.
	exhausted map[string]bool
	// beforeSMTPHealWrite, when set by tests, runs between ConfigureSMTP's
	// read of the smtp setting and its self-heal write. Nil in production.
	beforeSMTPHealWrite func()
}

// NotificationConfig holds threshold and delivery settings.
type NotificationConfig struct {
	ResetSoon time.Duration                // lead time for opt-in window-ending alerts
	Warning   float64                      // global warning threshold (default 80)
	Critical  float64                      // global critical threshold (default 95)
	Overrides map[string]ThresholdOverride // per provider+quota overrides (legacy key: quota only)
	Repeat    bool                         // re-alert while a quota stays over threshold
	Cooldown  time.Duration                // minimum time between repeated notifications
	Types     NotificationTypes            // which notification types are enabled
	Channels  NotificationChannels         // which delivery channels are enabled
}

// NotificationChannels controls which delivery channels are active.
type NotificationChannels struct {
	Email   bool `json:"email"`
	Push    bool `json:"push"`
	Webhook bool `json:"webhook"`
}

// ThresholdOverride allows per-quota threshold customization.
type ThresholdOverride struct {
	Warning        float64 `json:"warning"`
	Critical       float64 `json:"critical"`
	IsAbsolute     bool    `json:"is_absolute"`
	DisableReset   bool    `json:"disable_reset"`
	DisableWarning bool    `json:"disable_warning"`
	DisableCrit    bool    `json:"disable_critical"`
}

// NotificationTypes controls which notification types are enabled.
type NotificationTypes struct {
	Warning   bool `json:"warning"`
	Critical  bool `json:"critical"`
	Reset     bool `json:"reset"`
	AuthError bool `json:"auth_error"` // Auth failure notifications
	// ResetCreditExpiry warns before a banked Codex reset credit expires.
	ResetCreditExpiry bool `json:"reset_credit_expiry"`
	// ResetCreditGrant announces a newly available banked Codex reset credit.
	ResetCreditGrant bool `json:"reset_credit_grant"`
}

// QuotaStatus represents the current state of a quota for notification evaluation.
type QuotaStatus struct {
	ObservedAt    time.Time // captured by the successful provider poll, if supplied
	Provider      string
	QuotaKey      string
	AccountID     string // For multi-account providers (e.g., Codex)
	AccountName   string
	WeeklyUsage   string
	Reset         *store.CodexResetObservation
	AccountLabel  string // Names the account in the alert text; empty keeps the old text
	Utilization   float64
	Limit         float64
	ResetOccurred bool
	ResetAt       time.Time // when the quota window next resets (zero if unknown)
}

// New creates a new NotificationEngine with default configuration.
func New(s *store.Store, logger *slog.Logger) *NotificationEngine {
	return &NotificationEngine{
		store:  s,
		logger: logger,
		now:    time.Now,
		cfg: NotificationConfig{
			ResetSoon: 15 * time.Minute,
			Warning:   80,
			Critical:  95,
			Overrides: make(map[string]ThresholdOverride),
			Cooldown:  defaultNotificationCooldown,
			Types:     NotificationTypes{Warning: true, Critical: true, Reset: false, ResetCreditExpiry: true, ResetCreditGrant: true},
			Channels:  NotificationChannels{Email: true, Push: true},
		},
	}
}

// SetEncryptionKey sets the encryption key for decrypting sensitive data like SMTP passwords.
// The key should be a hex-encoded 32-byte string suitable for AES-256-GCM.
func (e *NotificationEngine) SetEncryptionKey(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.encryptionKey = key
}

// SetLegacyEncryptionKey sets an optional fallback key used only for
// one-time migration of legacy encrypted SMTP passwords.
func (e *NotificationEngine) SetLegacyEncryptionKey(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.legacyEncryptionKey = key
}

// Config returns a copy of the current notification config.
func (e *NotificationEngine) Config() NotificationConfig {
	e.mu.RLock()
	defer e.mu.RUnlock()
	cfg := e.cfg
	// Copy the map to prevent mutation
	overrides := make(map[string]ThresholdOverride, len(e.cfg.Overrides))
	for k, v := range e.cfg.Overrides {
		overrides[k] = v
	}
	cfg.Overrides = overrides
	return cfg
}

// notificationSettingsJSON matches the JSON shape saved by the handler's UpdateSettings.
type notificationSettingsJSON struct {
	ResetSoonMinutes        *int                  `json:"reset_soon_minutes,omitempty"`
	WarningThreshold        float64               `json:"warning_threshold"`
	CriticalThreshold       float64               `json:"critical_threshold"`
	NotifyWarning           bool                  `json:"notify_warning"`
	NotifyCritical          bool                  `json:"notify_critical"`
	NotifyReset             bool                  `json:"notify_reset"`
	NotifyAuthError         bool                  `json:"notify_auth_error"`
	NotifyResetCreditExpiry *bool                 `json:"notify_reset_credit_expiry"`
	NotifyResetCreditGrant  *bool                 `json:"notify_reset_credit_grant"`
	NotifyRepeat            bool                  `json:"notify_repeat"`
	CooldownMinutes         int                   `json:"cooldown_minutes"`
	Channels                *NotificationChannels `json:"channels,omitempty"`
	Overrides               []struct {
		QuotaKey       string  `json:"quota_key"`
		Provider       string  `json:"provider"`
		Warning        float64 `json:"warning"`
		Critical       float64 `json:"critical"`
		IsAbsolute     bool    `json:"is_absolute"`
		DisableReset   bool    `json:"disable_reset"`
		DisableWarning bool    `json:"disable_warning"`
		DisableCrit    bool    `json:"disable_critical"`
	} `json:"overrides"`
}

// Reload reads notification configuration from the settings table.
// The handler stores notifications as a single JSON blob under key "notifications".
func (e *NotificationEngine) Reload() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	v, err := e.store.GetSetting("notifications")
	if err != nil || v == "" {
		return nil // no notification settings saved yet, keep defaults
	}

	var notif notificationSettingsJSON
	if err := json.Unmarshal([]byte(v), &notif); err != nil {
		return fmt.Errorf("notify.Reload: invalid notifications JSON: %w", err)
	}
	if notif.ResetSoonMinutes != nil && *notif.ResetSoonMinutes > 0 {
		e.cfg.ResetSoon = time.Duration(*notif.ResetSoonMinutes) * time.Minute
	}

	if notif.WarningThreshold > 0 {
		e.cfg.Warning = notif.WarningThreshold
	}
	if notif.CriticalThreshold > 0 {
		e.cfg.Critical = notif.CriticalThreshold
	}
	// A zero or missing cooldown keeps the default rather than becoming "no
	// cooldown", so enabling repeat can never alert on every poll.
	if notif.CooldownMinutes > 0 {
		e.cfg.Cooldown = time.Duration(notif.CooldownMinutes) * time.Minute
	}
	e.cfg.Repeat = notif.NotifyRepeat
	e.cfg.Types = NotificationTypes{
		Warning:   notif.NotifyWarning,
		Critical:  notif.NotifyCritical,
		Reset:     notif.NotifyReset,
		AuthError: notif.NotifyAuthError,
		// Default on when the setting is absent: an expiring banked reset is
		// value the user asked to be warned about.
		ResetCreditExpiry: notif.NotifyResetCreditExpiry == nil || *notif.NotifyResetCreditExpiry,
		// Default on when absent, matching the expiry warning.
		ResetCreditGrant: notif.NotifyResetCreditGrant == nil || *notif.NotifyResetCreditGrant,
	}

	overrides := make(map[string]ThresholdOverride, len(notif.Overrides))
	for _, o := range notif.Overrides {
		key := strings.TrimSpace(o.QuotaKey)
		if key == "" {
			continue
		}
		if provider := normalizeNotificationProvider(o.Provider); provider != "legacy" {
			key = notificationOverrideKey(provider, key)
		}
		overrides[key] = ThresholdOverride{
			Warning:        o.Warning,
			Critical:       o.Critical,
			IsAbsolute:     o.IsAbsolute,
			DisableReset:   o.DisableReset,
			DisableWarning: o.DisableWarning,
			DisableCrit:    o.DisableCrit,
		}
	}
	e.cfg.Overrides = overrides

	if notif.Channels != nil {
		e.cfg.Channels = *notif.Channels
	} else {
		// Default: both channels enabled
		e.cfg.Channels = NotificationChannels{Email: true, Push: true}
	}

	return nil
}

// smtpSettingsJSON matches the JSON shape saved by the handler's UpdateSettings.
type smtpSettingsJSON struct {
	Events      *WebhookEvents `json:"events,omitempty"`
	Host        string         `json:"host"`
	Port        int            `json:"port"`
	Protocol    string         `json:"protocol"`
	Username    string         `json:"username"`
	Password    string         `json:"password"`
	FromAddress string         `json:"from_address"`
	FromName    string         `json:"from_name"`
	To          string         `json:"to"`
}

const (
	// maxStoredSMTPSecretLen bounds the stored SMTP password. Older releases
	// wrapped it in one more encryption layer on every Settings save (about
	// 4/3 growth per layer), so values of tens of KB exist in the field and
	// must still heal. 1 MiB covers about 30 layers; peeling it allocates a
	// few MB once. Anything larger is refused with a request to re-enter.
	maxStoredSMTPSecretLen = 1 << 20
	// maxSMTPPasswordLayers bounds nested-decryption work. The size cap
	// already limits real values to about 30 layers.
	maxSMTPPasswordLayers = 64
)

// DecryptSMTPPassword unwraps nested AES-GCM layers from a stored SMTP
// password, trying key and then legacyKey for each layer. It returns the
// innermost value it can read, the number of layers removed, and whether the
// legacy key was needed. A value that does not decrypt is returned as-is with
// zero layers (a plaintext password). GCM authentication means a real
// password never decrypts by accident.
func DecryptSMTPPassword(value, key, legacyKey string) (string, int, bool) {
	return decryptSMTPPasswordLayers(value, key, legacyKey, maxSMTPPasswordLayers)
}

// decryptSMTPPasswordLayers is DecryptSMTPPassword with the layer limit as a
// parameter, so tests can exercise the cap.
func decryptSMTPPasswordLayers(value, key, legacyKey string, maxLayers int) (string, int, bool) {
	layers := 0
	usedLegacy := false
	for layers < maxLayers && len(value) > 24 {
		decrypted, err := Decrypt(value, key)
		if err != nil {
			if legacyKey == "" || legacyKey == key {
				break
			}
			legacyDecrypted, legacyErr := Decrypt(value, legacyKey)
			if legacyErr != nil {
				break
			}
			decrypted = legacyDecrypted
			usedLegacy = true
		}
		value = decrypted
		layers++
	}
	return value, layers, usedLegacy
}

// ConfigureSMTP initializes or updates the SMTP mailer from DB settings.
// The handler stores SMTP config as a single JSON blob under key "smtp".
func (e *NotificationEngine) ConfigureSMTP() error {
	smtpJSON, err := e.store.GetSetting("smtp")
	if err != nil {
		return fmt.Errorf("notify.ConfigureSMTP: %w", err)
	}
	if smtpJSON == "" {
		e.mu.Lock()
		e.mailer = nil
		e.mu.Unlock()
		return nil
	}

	var s smtpSettingsJSON
	if err := json.Unmarshal([]byte(smtpJSON), &s); err != nil {
		return fmt.Errorf("notify.ConfigureSMTP: invalid smtp JSON: %w", err)
	}

	if s.Host == "" {
		e.mu.Lock()
		e.mailer = nil
		e.mu.Unlock()
		return nil
	}

	port := s.Port
	if port == 0 {
		port = 587
	}

	// Parse comma-separated recipients
	var toAddrs []string
	for _, addr := range strings.Split(s.To, ",") {
		addr = strings.TrimSpace(addr)
		if addr != "" {
			toAddrs = append(toAddrs, addr)
		}
	}

	// Decrypt SMTP password if encrypted. A value can be nested: older
	// releases re-encrypted the stored ciphertext on every Settings save that
	// left the password blank, and on admin password changes. Unwrapping only
	// the outer layer handed the remaining ciphertext to the server as the
	// password, an oversized AUTH PLAIN line that servers reject with "500
	// 5.5.2 Line too long". Peel every layer and store the result as one.
	password := s.Password
	e.mu.RLock()
	key := e.encryptionKey
	legacyKey := e.legacyEncryptionKey
	e.mu.RUnlock()

	if len(password) > maxStoredSMTPSecretLen {
		e.mu.Lock()
		e.mailer = nil
		e.mu.Unlock()
		if e.logger != nil {
			e.logger.Error("SMTP disabled: stored password is corrupt; re-enter it in Settings",
				"bytes", len(password))
		}
		return fmt.Errorf("notify.ConfigureSMTP: stored SMTP password is %d bytes, which is not a valid credential; re-enter it in Settings", len(password))
	}

	if key != "" && password != "" && len(password) > 24 {
		plaintext, layers, usedLegacy := DecryptSMTPPassword(password, key, legacyKey)
		password = plaintext
		if layers == 0 {
			// Decrypt failure can still mean plaintext or invalid ciphertext.
			e.logger.Debug("SMTP password decryption failed (may be plaintext)")
		} else if layers > 1 || usedLegacy {
			if reEncrypted, reEncErr := Encrypt(plaintext, key); reEncErr == nil {
				s.Password = reEncrypted
				if smtpJSONUpdated, marshalErr := json.Marshal(s); marshalErr == nil {
					if e.beforeSMTPHealWrite != nil {
						e.beforeSMTPHealWrite()
					}
					// Write only if the blob is still the one read above. A
					// Settings save or admin password re-key may have replaced
					// it meanwhile, possibly under a new key; overwriting that
					// with a value derived from the stale read would lose it.
					if saved, saveErr := e.store.CompareAndSetSetting("smtp", smtpJSON, string(smtpJSONUpdated)); saveErr != nil {
						e.logger.Warn("failed to persist normalized SMTP password", "error", saveErr)
					} else if !saved {
						e.logger.Info("skipped SMTP password normalization: settings changed concurrently")
					} else {
						e.logger.Info("normalized stored SMTP password to a single current-key layer",
							"layers_removed", layers, "legacy_key", usedLegacy)
					}
				} else {
					e.logger.Warn("failed to marshal SMTP settings during normalization", "error", marshalErr)
				}
			} else {
				e.logger.Warn("failed to re-encrypt SMTP password", "error", reEncErr)
			}
		}
	}

	cfg := SMTPConfig{
		Events:   s.Events,
		Host:     s.Host,
		Port:     port,
		Username: s.Username,
		Password: password,
		Protocol: s.Protocol,
		FromAddr: s.FromAddress,
		FromName: s.FromName,
		ToAddrs:  toAddrs,
	}

	e.mu.Lock()
	e.mailer = NewSMTPMailer(cfg, e.logger)
	e.mu.Unlock()

	return nil
}

// ConfigurePush initializes the push notification sender.
// Loads or generates VAPID keys, stored in the settings table as "vapid_keys".
func (e *NotificationEngine) ConfigurePush() error {
	keysJSON, err := e.store.GetSetting("vapid_keys")
	if err != nil {
		return fmt.Errorf("notify.ConfigurePush: %w", err)
	}

	var pub, priv string
	if keysJSON != "" {
		var keys struct {
			Public  string `json:"public"`
			Private string `json:"private"`
		}
		if err := json.Unmarshal([]byte(keysJSON), &keys); err != nil {
			return fmt.Errorf("notify.ConfigurePush: invalid vapid_keys JSON: %w", err)
		}
		pub = keys.Public
		priv = keys.Private
	}

	// Generate new keys if not present
	if pub == "" || priv == "" {
		pub, priv, err = GenerateVAPIDKeys()
		if err != nil {
			return fmt.Errorf("notify.ConfigurePush: %w", err)
		}
		keysData, _ := json.Marshal(map[string]string{"public": pub, "private": priv})
		if err := e.store.SetSetting("vapid_keys", string(keysData)); err != nil {
			return fmt.Errorf("notify.ConfigurePush: failed to save VAPID keys: %w", err)
		}
		e.logger.Info("Generated new VAPID key pair for push notifications")
	}

	sender, err := NewPushSender(pub, priv, "mailto:onwatch@localhost")
	if err != nil {
		return fmt.Errorf("notify.ConfigurePush: %w", err)
	}

	e.mu.Lock()
	e.pushSender = sender
	e.vapidPublicKey = pub
	e.mu.Unlock()

	return nil
}

// GetVAPIDPublicKey returns the VAPID public key for client-side push subscription.
func (e *NotificationEngine) GetVAPIDPublicKey() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.vapidPublicKey
}

// SendTestPush sends a test push notification to all subscribed devices.
func (e *NotificationEngine) SendTestPush() error {
	e.mu.RLock()
	sender := e.pushSender
	e.mu.RUnlock()

	if sender == nil {
		return fmt.Errorf("push notifications not configured")
	}

	subs, err := e.store.GetPushSubscriptions()
	if err != nil {
		return fmt.Errorf("failed to get subscriptions: %w", err)
	}

	if len(subs) == 0 {
		return fmt.Errorf("no push subscriptions found")
	}

	var lastErr error
	sent := 0
	for _, sub := range subs {
		ps := PushSubscription{Endpoint: sub.Endpoint}
		ps.Keys.P256dh = sub.P256dh
		ps.Keys.Auth = sub.Auth
		if err := sender.Send(ps, "[onWatch] Test Push", "Push notifications are working correctly."); err != nil {
			lastErr = err
			e.logger.Error("test push failed", "endpoint", sub.Endpoint, "error", err)
		} else {
			sent++
		}
	}

	if sent == 0 && lastErr != nil {
		return lastErr
	}

	return nil
}

// Check evaluates a quota status against thresholds and sends notifications if needed.
// Runs synchronously -- no goroutines spawned.
func (e *NotificationEngine) Check(status QuotaStatus) {
	e.mu.RLock()
	cfg := e.cfg
	channels := channelSet{
		mailer:  e.mailer,
		push:    e.pushSender,
		webhook: e.webhookSender,
		enabled: e.cfg.Channels,
	}
	e.mu.RUnlock()

	// Need at least one channel configured
	if !channels.any() {
		return
	}

	policy := newRepeatPolicy(cfg)

	// Handle reset: clear notification log so alerts can fire again in the new cycle
	provider := normalizeNotificationProvider(status.Provider)
	quotaKey := notificationQuotaKey(status)
	overrideKey := notificationOverrideKey(provider, status.QuotaKey)
	override, hasOverride := cfg.Overrides[overrideKey]
	if !hasOverride {
		// Backward compatibility: legacy settings keyed by quota only.
		override, hasOverride = cfg.Overrides[status.QuotaKey]
	}
	shortWindowBlocked := e.recordExhaustion(provider, status)
	if status.ResetOccurred {
		if err := e.store.ClearNotificationLog(provider, "starter:"+quotaKey); err != nil {
			e.logger.Error("failed to clear starter failure on reset", "error", err)
		}
		if err := e.store.ClearNotificationLog(provider, quotaKey); err != nil {
			e.logger.Error("failed to clear notification log on reset", "error", err)
		}
		if cfg.Types.Reset && !(hasOverride && override.DisableReset) && !shortWindowBlocked {
			e.sendNotification(channels, policy, status, EventReset, 0)
		}
		return
	}

	// These events are independently selected by SMTP/webhook, and fire once
	// per reported window even when repeating usage alerts is enabled.
	eventChannels := channels
	eventChannels.enabled.Push = false
	if status.Utilization >= 100 && (channels.emailEnabled(EventExhausted) || channels.webhookEnabled(EventExhausted)) {
		e.sendNotification(eventChannels, repeatPolicy{}, status, EventExhausted, 100)
	}
	remaining := status.ResetAt.Sub(e.clock())
	if !status.ResetAt.IsZero() && remaining > 0 && remaining <= cfg.ResetSoon && !shortWindowBlocked &&
		(channels.emailEnabled(EventResetSoon) || channels.webhookEnabled(EventResetSoon)) {
		e.sendNotification(eventChannels, repeatPolicy{}, status, EventResetSoon, 0)
	}

	// Resolve thresholds
	warningThreshold := cfg.Warning
	criticalThreshold := cfg.Critical
	if hasOverride {
		if override.IsAbsolute && status.Limit > 0 {
			if override.Warning > 0 {
				warningThreshold = (override.Warning / status.Limit) * 100
			}
			if override.Critical > 0 {
				criticalThreshold = (override.Critical / status.Limit) * 100
			}
		} else {
			if override.Warning > 0 {
				warningThreshold = override.Warning
			}
			if override.Critical > 0 {
				criticalThreshold = override.Critical
			}
		}
	}

	// Check critical first (higher priority)
	if status.Utilization >= criticalThreshold && cfg.Types.Critical && !(hasOverride && override.DisableCrit) {
		e.sendNotification(channels, policy, status, EventCritical, criticalThreshold)
		return
	}

	// Check warning
	if status.Utilization >= warningThreshold && cfg.Types.Warning && !(hasOverride && override.DisableWarning) {
		e.sendNotification(channels, policy, status, EventWarning, warningThreshold)
		return
	}
}

// recordExhaustion remembers whether this quota is spent and reports whether
// status is a 5-hour window whose account's weekly limit is spent. A new
// 5-hour window gives no usable quota then, so its reset and reset-soon alerts
// are noise. The weekly reading comes from the previous poll, since trackers
// report resets before the poll's threshold checks run.
func (e *NotificationEngine) recordExhaustion(provider string, status QuotaStatus) bool {
	scoped := func(quotaKey string) string {
		s := status
		s.QuotaKey = quotaKey
		return provider + "|" + notificationQuotaKey(s)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.exhausted == nil {
		e.exhausted = make(map[string]bool)
	}
	e.exhausted[scoped(status.QuotaKey)] = !status.ResetOccurred && status.Utilization >= 100
	for _, weekly := range weeklyQuotaKeys(status.QuotaKey) {
		if e.exhausted[scoped(weekly)] {
			return true
		}
	}
	return false
}

// RememberUsage records a stored reading without evaluating any alert. Agents
// call it at startup with their latest snapshot, so a reset detected on the
// first poll after a restart still knows whether the weekly limit is spent. A
// reading whose window has already reset is not taken as exhausted.
func (e *NotificationEngine) RememberUsage(status QuotaStatus) {
	status.ResetOccurred = !status.ResetAt.IsZero() && !status.ResetAt.After(e.clock())
	e.recordExhaustion(normalizeNotificationProvider(status.Provider), status)
}

// weeklyQuotaKeys names the weekly quotas that gate a 5-hour window key:
// five_hour pairs with seven_day (Codex, Anthropic) or weekly (Command Code),
// and Antigravity's "<group>-5h" pairs with "<group>-weekly".
func weeklyQuotaKeys(quotaKey string) []string {
	switch {
	case quotaKey == "five_hour":
		return []string{"seven_day", "weekly"}
	case strings.HasSuffix(quotaKey, "-5h"):
		return []string{strings.TrimSuffix(quotaKey, "-5h") + "-weekly"}
	}
	return nil
}

// CheckCodexReset attaches persisted observations to the account-scoped reset.
func (e *NotificationEngine) CheckCodexReset(accountID int64, quotaName string) {
	status := QuotaStatus{Provider: "codex", AccountID: fmt.Sprintf("%d", accountID), QuotaKey: quotaName, ResetOccurred: true}
	if observations, err := e.store.QueryCodexResetObservations(accountID, 20); err == nil {
		for _, observation := range observations {
			if observation.QuotaName == quotaName {
				status.Reset = &observation
				status.ObservedAt = observation.ObservedAt
				if observation.AfterPercent != nil {
					status.Utilization = *observation.AfterPercent
				}
				if observation.NextResetAt != nil {
					status.ResetAt = *observation.NextResetAt
				}
				break
			}
		}
	} else {
		e.logger.Warn("Could not load Codex reset evidence", "error", err, "account_id", accountID)
	}
	e.Check(status)
}

// SendTestEmail sends a test email to verify SMTP configuration.
func (e *NotificationEngine) SendTestEmail() error {
	e.mu.RLock()
	mailer := e.mailer
	e.mu.RUnlock()

	if mailer == nil {
		return fmt.Errorf("SMTP not configured")
	}

	subject := "[onWatch] Test Email"
	body := "This is a test email from onWatch.\n\nIf you received this, your SMTP settings are configured correctly.\n\n-- Sent by onWatch"
	return mailer.Send(subject, body)
}

// TestSMTPDiag sends a test email and returns diagnostics from the connection.
// Uses a single SMTP connection for both diagnostics and delivery.
func (e *NotificationEngine) TestSMTPDiag() (string, error) {
	e.mu.RLock()
	mailer := e.mailer
	e.mu.RUnlock()

	if mailer == nil {
		return "", fmt.Errorf("SMTP not configured")
	}

	subject := "[onWatch] Test Email"
	body := "This is a test email from onWatch.\n\nIf you received this, your SMTP settings are configured correctly.\n\n-- Sent by onWatch"
	res := mailer.SendWithDiag(subject, body)
	return res.Diagnostics, res.Error
}

// defaultNotificationCooldown is the gap between repeated alerts when no
// cooldown is configured. Repeats must never fall back to "no cooldown", which
// would alert on every poll.
const defaultNotificationCooldown = 30 * time.Minute

// repeatPolicy controls whether an alert that already fired for the current
// quota cycle may fire again, and how long the gap must be.
type repeatPolicy struct {
	enabled  bool
	cooldown time.Duration
}

// newRepeatPolicy builds the policy for a send, guaranteeing a positive
// cooldown whenever repeats are on.
func newRepeatPolicy(cfg NotificationConfig) repeatPolicy {
	cooldown := cfg.Cooldown
	if cooldown <= 0 {
		cooldown = defaultNotificationCooldown
	}
	return repeatPolicy{enabled: cfg.Repeat, cooldown: cooldown}
}

// sendNotification sends notifications via enabled channels.
//
// By default each provider+quota+type combination fires at most once per cycle;
// the notification_log entry is cleared on quota reset (see Check/ResetOccurred).
// When repeat is enabled the alert fires again once the cooldown has elapsed,
// which is what makes the configured cooldown meaningful.
func (e *NotificationEngine) sendNotification(channels channelSet, policy repeatPolicy, status QuotaStatus, notifType string, threshold float64) {
	provider := normalizeNotificationProvider(status.Provider)
	quotaKey := notificationQuotaKey(status)
	sentAt, _, err := e.store.GetLastNotification(provider, quotaKey, notifType)
	if err != nil {
		e.logger.Error("failed to check notification log", "error", err)
		return
	}
	if !sentAt.IsZero() {
		// Already sent for this cycle - skip (log is cleared on reset)
		if !policy.enabled {
			e.logger.Debug("notification already sent for this cycle",
				"quota", quotaKey, "type", notifType,
				"sent_at", sentAt)
			return
		}
		// Repeating, but not before the cooldown has elapsed.
		if elapsed := e.clock().Sub(sentAt); elapsed < policy.cooldown {
			e.logger.Debug("notification within cooldown",
				"quota", quotaKey, "type", notifType,
				"sent_at", sentAt, "elapsed", elapsed, "cooldown", policy.cooldown)
			return
		}
	}

	status.AccountName = strings.TrimSpace(status.AccountLabel)
	if status.AccountName == "" {
		status.AccountName = e.accountName(status.Provider, status.AccountID)
	}
	status.WeeklyUsage = e.weeklyUsage(status)
	subject := e.buildSubject(status, notifType)
	body := e.buildBody(status, notifType)
	sent := false

	// Send via email if enabled and configured
	if channels.emailEnabled(notifType) {
		if err := channels.mailer.Send(subject, body); err != nil {
			e.logger.Error("failed to send email notification", "error", err,
				"quota", quotaKey, "type", notifType)
		} else {
			sent = true
		}
	}

	// Send via push if enabled and configured
	if channels.enabled.Push && channels.push != nil {
		subs, err := e.store.GetPushSubscriptions()
		if err != nil {
			e.logger.Error("failed to get push subscriptions", "error", err)
		} else {
			for _, sub := range subs {
				ps := PushSubscription{Endpoint: sub.Endpoint}
				ps.Keys.P256dh = sub.P256dh
				ps.Keys.Auth = sub.Auth
				if err := channels.push.Send(ps, subject, body); err != nil {
					e.logger.Error("failed to send push notification", "error", err,
						"endpoint", sub.Endpoint)
					// If subscription is gone (410), remove it
					if strings.Contains(err.Error(), "410") {
						e.store.DeletePushSubscription(sub.Endpoint)
					}
				} else {
					sent = true
				}
			}
		}
	}

	// Send via webhook if enabled and configured
	if channels.deliverWebhook(e.logger, webhookPayloadForQuota(status, notifType, subject, body, threshold)) {
		sent = true
	}

	// Log the notification only if at least one channel succeeded
	if sent {
		if err := e.store.UpsertNotificationLogAt(provider, quotaKey, notifType, status.Utilization, e.clock()); err != nil {
			e.logger.Error("failed to log notification", "error", err)
		}
	}
}

// clock returns the engine's time source, defaulting to time.Now for engines
// built before the field existed (e.g. zero-value structs in tests).
func (e *NotificationEngine) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func normalizeNotificationProvider(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		return "legacy"
	}
	return p
}

func notificationOverrideKey(provider, quotaKey string) string {
	return normalizeNotificationProvider(provider) + ":" + strings.TrimSpace(quotaKey)
}

// notificationQuotaKey generates a unique key for notification tracking.
// For multi-account providers like Codex, the key includes the account ID.
func notificationQuotaKey(status QuotaStatus) string {
	key := status.QuotaKey
	// Include account ID for multi-account providers (Codex)
	// AccountID "1" is the default account, so we only prefix for other accounts
	if status.AccountID != "" && status.AccountID != "1" {
		key = status.AccountID + ":" + key
	}
	return key
}

// titleCase capitalizes the first letter of a string.
func titleCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// buildSubject creates the email subject line.
func (e *NotificationEngine) buildSubject(status QuotaStatus, notifType string) string {
	context := providerLabel(status.Provider)
	if status.AccountName == "" {
		status.AccountName = strings.TrimSpace(status.AccountLabel)
	}
	if status.AccountName != "" {
		context += " | " + status.AccountName
	}
	quota := quotaLabel(status.QuotaKey)
	switch notifType {
	case EventExhausted:
		return fmt.Sprintf("%s | %s | Quota exhausted", context, quota)
	case EventResetSoon:
		return fmt.Sprintf("%s | %s | Window resets soon", context, quota)
	case EventCritical:
		return fmt.Sprintf("[CRITICAL] %s | %s at %.1f%%", context, quota, status.Utilization)
	case EventWarning:
		return fmt.Sprintf("[WARNING] %s | %s at %.1f%%", context, quota, status.Utilization)
	case EventReset:
		cause := "Reset detected"
		if status.Reset != nil {
			cause = resetCauseLabel(status.Reset.Cause)
		}
		return fmt.Sprintf("%s | %s | %s", context, quota, cause)
	default:
		return fmt.Sprintf("%s | %s", context, quota)
	}
}

func (e *NotificationEngine) buildBody(status QuotaStatus, notifType string) string {
	var sb strings.Builder
	if notifType == EventReset {
		sb.WriteString(resetMessage(status) + "\n\n")
	}
	fmt.Fprintf(&sb, "Provider: %s\n", providerLabel(status.Provider))
	if status.AccountName == "" {
		status.AccountName = strings.TrimSpace(status.AccountLabel)
	}
	if status.AccountName != "" {
		fmt.Fprintf(&sb, "Account: %s\n", status.AccountName)
	}
	fmt.Fprintf(&sb, "Limit: %s\n", quotaLabel(status.QuotaKey))
	if status.Reset != nil {
		fmt.Fprintf(&sb, "Usage: %s\nPrevious due time: %s\nNext due time: %s\nObserved: %s\n", usageChange(status.Reset.BeforePercent, status.Reset.AfterPercent), notificationTime(status.Reset.PreviousResetAt), notificationTime(status.Reset.NextResetAt), status.Reset.ObservedAt.UTC().Format(time.RFC3339))
	} else if notifType != EventReset {
		fmt.Fprintf(&sb, "Usage: %.1f%% used | %.1f%% remaining\n", status.Utilization, remainingPercent(status.Utilization))
	}
	if !status.ObservedAt.IsZero() {
		fmt.Fprintf(&sb, "Usage observed: %s\n", notificationTime(&status.ObservedAt))
	}
	if !status.ResetAt.IsZero() && status.Reset == nil {
		fmt.Fprintf(&sb, "Next reset: %s\n", notificationTime(&status.ResetAt))
	}
	if status.WeeklyUsage != "" {
		fmt.Fprintf(&sb, "Weekly limit: %s\n", status.WeeklyUsage)
	}
	sb.WriteString("\nOnWatch")
	return sb.String()
}

// AuthErrorAlert represents an authentication error for notification purposes.
type AuthErrorAlert struct {
	Provider    string
	Title       string
	Message     string
	AccountID   string // For multi-account providers
	IsRecovable bool   // If false, requires manual re-authentication
}

// SendAuthErrorNotification sends an auth error alert via email and/or push.
// Also creates an in-dashboard system alert for when the user logs in.
// Returns true if at least one notification was sent successfully.
func (e *NotificationEngine) SendAuthErrorNotification(alert AuthErrorAlert) bool {
	e.mu.RLock()
	cfg := e.cfg
	channels := channelSet{mailer: e.mailer, push: e.pushSender, webhook: e.webhookSender, enabled: e.cfg.Channels}
	e.mu.RUnlock()

	// Check if auth error notifications are enabled
	if !cfg.Types.AuthError {
		return false
	}

	// Build notification content
	subject := fmt.Sprintf("[AUTH ERROR] %s - %s", titleCase(alert.Provider), alert.Title)
	body := e.buildAuthErrorBody(alert)

	sent := false

	// Send via email if enabled and configured
	if channels.emailEnabled(EventAuthError) {
		if err := channels.mailer.Send(subject, body); err != nil {
			e.logger.Error("failed to send auth error email", "error", err, "provider", alert.Provider)
		} else {
			sent = true
			e.logger.Info("sent auth error email notification", "provider", alert.Provider)
		}
	}

	// Send via push if enabled and configured
	if channels.enabled.Push && channels.push != nil {
		subs, err := e.store.GetPushSubscriptions()
		if err != nil {
			e.logger.Error("failed to get push subscriptions", "error", err)
		} else {
			for _, sub := range subs {
				ps := PushSubscription{Endpoint: sub.Endpoint}
				ps.Keys.P256dh = sub.P256dh
				ps.Keys.Auth = sub.Auth
				if err := channels.push.Send(ps, subject, alert.Message); err != nil {
					e.logger.Error("failed to send auth error push", "error", err, "endpoint", sub.Endpoint)
					if strings.Contains(err.Error(), "410") {
						e.store.DeletePushSubscription(sub.Endpoint)
					}
				} else {
					sent = true
				}
			}
		}
	}

	// Send via webhook if enabled and configured
	if channels.deliverWebhook(e.logger, WebhookPayload{
		Event:       EventAuthError,
		Provider:    normalizeNotificationProvider(alert.Provider),
		AccountID:   alert.AccountID,
		AccountName: e.accountName(alert.Provider, alert.AccountID),
		Title:       subject,
		Message:     alert.Message,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}) {
		sent = true
	}

	// Create in-dashboard system alert (always, regardless of delivery success)
	severity := "warning"
	if !alert.IsRecovable {
		severity = "error"
	}
	alertType := "auth_error"
	if !alert.IsRecovable {
		alertType = "token_refresh_failed"
	}

	// Check if there's already an active alert of this type for this provider
	hasActive, err := e.store.HasActiveAlertOfType(alert.Provider, alertType)
	if err != nil {
		e.logger.Error("failed to check for existing alert", "error", err)
	}
	if !hasActive {
		metadata := ""
		if alert.AccountID != "" {
			metadata = fmt.Sprintf(`{"account_id":"%s"}`, alert.AccountID)
		}
		if _, err := e.store.CreateSystemAlert(
			alert.Provider, alertType, alert.Title, alert.Message, severity, metadata,
		); err != nil {
			e.logger.Error("failed to create system alert", "error", err)
		}
	}

	return sent
}

// buildAuthErrorBody creates the email body for auth error notifications.
func (e *NotificationEngine) buildAuthErrorBody(alert AuthErrorAlert) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Provider: %s\n", titleCase(alert.Provider)))
	sb.WriteString(fmt.Sprintf("Issue: %s\n", alert.Title))
	sb.WriteString(fmt.Sprintf("Details: %s\n", alert.Message))
	if alert.AccountID != "" {
		sb.WriteString(fmt.Sprintf("Account: %s\n", alert.AccountID))
	}
	sb.WriteString(fmt.Sprintf("Time: %s\n", time.Now().UTC().Format(time.RFC3339)))
	sb.WriteString("\n")
	if alert.IsRecovable {
		sb.WriteString("This issue may resolve automatically. If it persists, please check your credentials.\n")
	} else {
		sb.WriteString("ACTION REQUIRED: Please re-authenticate to resume quota tracking.\n")
	}
	sb.WriteString("\n-- Sent by onWatch")
	return sb.String()
}

// channelSet bundles the delivery channels resolved for a single notification,
// so a send does not have to re-acquire the engine lock per channel.
type channelSet struct {
	mailer  *SMTPMailer
	push    *PushSender
	webhook *WebhookSender
	enabled NotificationChannels
}

// any reports whether at least one channel is both configured and enabled, so
// Check can skip per-quota log reads and message formatting when nothing could
// deliver anyway.
func (c channelSet) any() bool {
	return (c.enabled.Email && c.mailer != nil) ||
		(c.enabled.Push && c.push != nil) ||
		(c.enabled.Webhook && c.webhook != nil)
}

// emailEnabled preserves legacy email types when no selection has been saved.
func (c channelSet) emailEnabled(event string) bool {
	if !c.enabled.Email || c.mailer == nil {
		return false
	}
	if events := c.mailer.config.Events; events != nil {
		return events.Enabled(event)
	}
	return event != EventStarterSuccess && event != EventStarterFailure && event != EventExhausted && event != EventResetSoon
}

// webhookEnabled reports whether the webhook channel should deliver this event.
func (c channelSet) webhookEnabled(event string) bool {
	return c.enabled.Webhook && c.webhook != nil && c.webhook.Enabled(event)
}

// deliverWebhook sends payload if the webhook channel is enabled for its event.
// Returns true only when a delivery succeeded, so callers can treat it like the
// other channels when deciding whether to log the notification as sent.
func (c channelSet) deliverWebhook(logger *slog.Logger, payload WebhookPayload) bool {
	if !c.webhookEnabled(payload.Event) {
		return false
	}
	if err := c.webhook.Send(payload); err != nil {
		logger.Error("failed to send webhook notification", "error", err,
			"event", payload.Event, "provider", payload.Provider, "quota", payload.QuotaKey)
		return false
	}
	return true
}

// webhookPayloadForQuota builds the JSON payload for a quota threshold or reset event.
func webhookPayloadForQuota(status QuotaStatus, event, title, message string, threshold float64) WebhookPayload {
	payload := WebhookPayload{
		Event:       event,
		Provider:    normalizeNotificationProvider(status.Provider),
		QuotaKey:    status.QuotaKey,
		AccountID:   status.AccountID,
		AccountName: status.AccountName,
		WeeklyUsage: status.WeeklyUsage,
		Reset:       status.Reset,
		Title:       title,
		Message:     message,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}

	utilization := status.Utilization
	if event != EventReset || status.Reset != nil && status.Reset.AfterPercent != nil {
		payload.Utilization = &utilization
		remaining := remainingPercent(utilization)
		payload.Remaining = &remaining
	}
	if !status.ObservedAt.IsZero() {
		payload.ObservedAt = status.ObservedAt.UTC().Format(time.RFC3339)
	}
	if status.Limit > 0 {
		limit := status.Limit
		payload.Limit = &limit
	}
	if threshold > 0 {
		t := threshold
		payload.Threshold = &t
	}
	if !status.ResetAt.IsZero() {
		payload.ResetAt = status.ResetAt.UTC().Format(time.RFC3339)
	}
	return payload
}

// ConfigureWebhook initializes or updates the webhook sender from DB settings.
// The handler stores webhook config as a single JSON blob under key "webhook",
// in the WebhookConfig shape.
func (e *NotificationEngine) ConfigureWebhook() error {
	raw, err := e.store.GetSetting("webhook")
	if err != nil {
		return fmt.Errorf("notify.ConfigureWebhook: %w", err)
	}

	var cfg WebhookConfig
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return fmt.Errorf("notify.ConfigureWebhook: invalid webhook JSON: %w", err)
		}
	}
	cfg.URL = strings.TrimSpace(cfg.URL)

	var sender *WebhookSender
	if cfg.URL != "" {
		// Decrypt the bearer token. Tokens are stored with the "enc:" prefix, so
		// an unprefixed value is plaintext (a pre-encryption config) and passes
		// through unchanged. A token that cannot be decrypted is dropped rather
		// than sent as ciphertext: the endpoint's 401 is then visible in the
		// logs and the test button, instead of tripping the breaker in silence.
		e.mu.RLock()
		key := e.encryptionKey
		e.mu.RUnlock()
		if IsEncryptedValue(cfg.BearerToken) {
			decrypted, err := DecryptFromStorage(cfg.BearerToken, key)
			if err != nil {
				e.logger.Warn("webhook bearer token could not be decrypted; delivering without it - re-enter the token in settings", "error", err)
				cfg.BearerToken = ""
			} else {
				cfg.BearerToken = decrypted
			}
		}
		sender = NewWebhookSender(cfg, e.logger)
	}

	e.mu.Lock()
	previous := e.webhookSender
	e.webhookSender = sender
	e.mu.Unlock()

	if previous != nil {
		previous.Close()
	}
	return nil
}

// StarterEvent describes an auto quota-starter outcome.
type StarterEvent struct {
	Provider  string
	QuotaKey  string
	QuotaKeys []string
	AccountID string
	Success   bool
	Detail    string // failure reason, or extra context on success
}

// SendStarterEvent delivers an auto quota-starter outcome to selected channels.
//
// Failures notify once per account/window until a successful start or observed
// reset clears the durable failure record. Failed delivery remains retryable.
func (e *NotificationEngine) SendStarterEvent(ev StarterEvent) {
	e.starterNotifyMu.Lock()
	defer e.starterNotifyMu.Unlock()
	provider := normalizeNotificationProvider(ev.Provider)
	keys := ev.QuotaKeys
	if len(keys) == 0 {
		keys = []string{ev.QuotaKey}
	}
	pending := make([]string, 0, len(keys))
	failureKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		failureKey := "starter:" + notificationQuotaKey(QuotaStatus{QuotaKey: key, AccountID: ev.AccountID})
		if e.store != nil {
			if ev.Success {
				if err := e.store.ClearNotificationLog(provider, failureKey); err != nil {
					e.logger.Error("failed to clear starter failure after success", "error", err)
				}
			} else {
				sentAt, _, err := e.store.GetLastNotification(provider, failureKey, EventStarterFailure)
				if err == nil && !sentAt.IsZero() {
					continue
				}
			}
		}
		pending = append(pending, key)
		failureKeys = append(failureKeys, failureKey)
	}
	if len(pending) == 0 {
		return
	}
	ev.QuotaKey, ev.QuotaKeys = "", pending
	if len(pending) == 1 {
		ev.QuotaKey, ev.QuotaKeys = pending[0], nil
	}
	limitLabel := quotaLabels(pending)
	e.mu.RLock()
	channels := channelSet{mailer: e.mailer, webhook: e.webhookSender, enabled: e.cfg.Channels}
	e.mu.RUnlock()

	event := EventStarterFailure
	if ev.Success {
		event = EventStarterSuccess
	}
	if !channels.webhookEnabled(event) && !channels.emailEnabled(event) {
		return
	}

	account := e.accountName(provider, ev.AccountID)
	context := providerLabel(provider)
	if account != "" {
		context += " | " + account
	}
	title := fmt.Sprintf("[QUOTA STARTER] %s %s ping failed", context, limitLabel)
	message := "The auto quota-starter ping did not complete."
	if ev.Success {
		title = fmt.Sprintf("[QUOTA STARTER] %s %s request sent", context, limitLabel)
		message = "onWatch sent one small starter request for " + limitLabel + ". Check the dashboard for confirmation from a later quota reading."
	}
	blockedBy := ""
	if !ev.Success && (strings.Contains(ev.Detail, "status code 429") || strings.Contains(ev.Detail, "Weekly limit exhausted")) {
		message = "The starter request was rate-limited (HTTP 429). Recent usage data could not identify the blocking limit."
		if strings.Contains(ev.Detail, "Weekly limit exhausted") {
			message = "The starter was skipped because the latest poll reported exhausted weekly quota."
		}
		if provider == "codex" && e.store != nil {
			accountID, err := strconv.ParseInt(ev.AccountID, 10, 64)
			if ev.AccountID == "" {
				accountID, err = store.DefaultCodexAccountID, nil
			}
			if err == nil && accountID > 0 {
				if snapshot, err := e.store.QueryLatestCodex(accountID); err == nil && snapshot != nil {
					age := e.clock().Sub(snapshot.CapturedAt)
					for _, q := range snapshot.Quotas {
						if q.Name == "seven_day" && q.Utilization >= 100 && age >= 0 && age <= 10*time.Minute && (q.ResetsAt == nil || q.ResetsAt.After(e.clock())) {
							blockedBy = "Weekly limit"
							title = fmt.Sprintf("[QUOTA STARTER] %s %s could not start: weekly limit exhausted", context, limitLabel)
							message = fmt.Sprintf("The %s could not start. This account's latest usage report shows its weekly limit exhausted (%.1f%% used). Weekly reset: %s. Wait for the weekly reset or use another account with available quota.", limitLabel, q.Utilization, notificationTime(q.ResetsAt))
							break
						}
					}
				}
			}
		}
	}
	if ev.Detail != "" {
		message = message + " " + ev.Detail
	}
	weeklyUsage := e.weeklyUsage(QuotaStatus{Provider: provider, AccountID: ev.AccountID})

	payload := WebhookPayload{
		Event:       event,
		Provider:    provider,
		QuotaKey:    ev.QuotaKey,
		QuotaKeys:   ev.QuotaKeys,
		AccountID:   ev.AccountID,
		AccountName: account,
		WeeklyUsage: weeklyUsage,
		BlockedBy:   blockedBy,
		Title:       title,
		Message:     message,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}

	sent := false
	if channels.emailEnabled(event) {
		body := message
		if ev.AccountID != "" {
			body += "\nAccount: " + account
		}
		if weeklyUsage != "" {
			body += "\nWeekly limit: " + weeklyUsage
		}
		if err := channels.mailer.Send(title, body); err != nil {
			e.logger.Error("failed to send quota-starter email", "error", err, "event", event)
		} else {
			sent = true
		}
	}
	if channels.deliverWebhook(e.logger, payload) {
		sent = true
	}
	if !ev.Success && sent && e.store != nil {
		for _, failureKey := range failureKeys {
			if err := e.store.UpsertNotificationLogAt(provider, failureKey, EventStarterFailure, 0, e.clock()); err != nil {
				e.logger.Error("failed to record starter failure notification", "error", err)
			}
		}
	}
}

// ResetCreditExpiryAlert describes a banked Codex reset credit that is about to
// expire. The message names the account (label, never tokens) and when the
// credit expires.
type ResetCreditExpiryAlert struct {
	AccountID   string
	AccountName string
	CreditID    string
	Title       string
	ExpiresAt   time.Time
}

// SendResetCreditExpiryNotification delivers one expiry warning for a banked
// reset credit (issue #152). Dedupe lives in the credit row (notified_at), so
// this is the transport only: the caller claims the row first.
//
// It returns true when at least one configured channel accepted the message, so
// the caller can release a claim whose delivery reached nothing and retry on a
// later fetch.
func (e *NotificationEngine) SendResetCreditExpiryNotification(alert ResetCreditExpiryAlert) bool {
	e.mu.RLock()
	cfg := e.cfg
	channels := channelSet{
		mailer:  e.mailer,
		push:    e.pushSender,
		webhook: e.webhookSender,
		enabled: e.cfg.Channels,
	}
	e.mu.RUnlock()

	// Respect the shared notification type switch: turning operational alerts
	// off silences these too.
	if !cfg.Types.ResetCreditExpiry {
		return false
	}

	account := strings.TrimSpace(alert.AccountName)
	if account == "" {
		account = "Codex account " + alert.AccountID
	}
	creditTitle := strings.TrimSpace(alert.Title)
	if creditTitle == "" {
		creditTitle = "Reset credit"
	}
	expires := alert.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")

	subject := fmt.Sprintf("[RESET CREDIT] %s credit expires %s", titleCase("codex"), expires)
	message := fmt.Sprintf(
		"A banked Codex reset credit for %s expires at %s (%s). For reference, the Codex CLI exposes it under /usage, where you can redeem it before it expires.",
		account, expires, creditTitle,
	)

	sent := false
	if channels.enabled.Email && channels.mailer != nil {
		if err := channels.mailer.Send(subject, message); err != nil {
			e.logger.Error("failed to send reset-credit expiry email", "error", err, "account", alert.AccountID)
		} else {
			sent = true
		}
	}
	if channels.enabled.Push && channels.push != nil {
		subs, err := e.store.GetPushSubscriptions()
		if err != nil {
			e.logger.Error("failed to get push subscriptions", "error", err)
		} else {
			for _, sub := range subs {
				ps := PushSubscription{Endpoint: sub.Endpoint}
				ps.Keys.P256dh = sub.P256dh
				ps.Keys.Auth = sub.Auth
				if err := channels.push.Send(ps, subject, message); err != nil {
					e.logger.Error("failed to send reset-credit expiry push", "error", err, "endpoint", sub.Endpoint)
					if strings.Contains(err.Error(), "410") {
						e.store.DeletePushSubscription(sub.Endpoint)
					}
				} else {
					sent = true
				}
			}
		}
	}
	if channels.deliverWebhook(e.logger, WebhookPayload{
		Event:       EventResetCreditExpiry,
		Provider:    "codex",
		QuotaKey:    alert.CreditID,
		AccountID:   alert.AccountID,
		AccountName: account,
		ResetAt:     alert.ExpiresAt.UTC().Format(time.RFC3339),
		Title:       subject,
		Message:     message,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}) {
		sent = true
	}
	return sent
}

// SendTestWebhook posts a test payload to verify the webhook configuration.

// It ignores the per-event toggles so the endpoint can be verified during setup.
func (e *NotificationEngine) SendTestWebhook() error {
	e.mu.RLock()
	sender := e.webhookSender
	e.mu.RUnlock()

	if sender == nil {
		return fmt.Errorf("webhook not configured")
	}

	return sender.SendTest(WebhookPayload{
		Event:     EventTest,
		Provider:  "onwatch",
		Title:     "[onWatch] Test Webhook",
		Message:   "This is a test notification from onWatch. Your webhook endpoint is reachable.",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})
}

// ResetCreditGrant describes one newly available banked Codex reset credit.
type ResetCreditGrant struct {
	CreditID  string
	Title     string
	GrantedAt *time.Time
	ExpiresAt *time.Time
	// ExpiryUnknown marks a backend expiry that cannot be trusted. The message
	// says so instead of omitting the date silently.
	ExpiryUnknown bool
}

// ResetCreditGrantAlert batches the reset credits discovered in one detail
// fetch so a simultaneous grant produces one message.
type ResetCreditGrantAlert struct {
	AccountID   string
	AccountName string
	Credits     []ResetCreditGrant
}

// SendResetCreditGrantNotification delivers one message for newly available
// banked reset credits. Dedupe lives in the credit rows (grant_notified_at), so
// the caller claims each row before calling this and releases the claims if no
// channel accepted the message. Returns true when at least one channel
// succeeded. Delivery is at-most-once per claim; it is not a guarantee across a
// process crash between the send and the next poll.
func (e *NotificationEngine) SendResetCreditGrantNotification(alert ResetCreditGrantAlert) bool {
	e.mu.RLock()
	cfg := e.cfg
	channels := channelSet{
		mailer:  e.mailer,
		push:    e.pushSender,
		webhook: e.webhookSender,
		enabled: e.cfg.Channels,
	}
	e.mu.RUnlock()

	if !cfg.Types.ResetCreditGrant || len(alert.Credits) == 0 {
		return false
	}

	account := strings.TrimSpace(alert.AccountName)
	if account == "" {
		account = "Codex account " + alert.AccountID
	}

	count := len(alert.Credits)
	noun := "reset credit"
	if count != 1 {
		noun = "reset credits"
	}
	subject := fmt.Sprintf("[RESET CREDIT] %s: %d new %s", account, count, noun)
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d new banked Codex %s for %s.\n", count, noun, account)
	for _, credit := range alert.Credits {
		label := strings.TrimSpace(credit.Title)
		if label == "" {
			label = "Reset credit"
		}
		fmt.Fprintf(&sb, "\n- %s", label)
		if credit.GrantedAt != nil {
			fmt.Fprintf(&sb, " granted %s", credit.GrantedAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		if credit.ExpiresAt != nil {
			fmt.Fprintf(&sb, " expires %s", credit.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"))
		} else if credit.ExpiryUnknown {
			sb.WriteString(" (expiry unknown)")
		}
	}
	sb.WriteString("\n\nFor reference, the Codex CLI exposes banked reset credits under /usage.")
	sb.WriteString("\n\n-- Sent by onWatch")
	message := sb.String()

	sent := false
	if channels.emailEnabled(EventResetCreditGrant) {
		if err := channels.mailer.Send(subject, message); err != nil {
			e.logger.Error("failed to send reset-credit grant email", "error", err, "account", alert.AccountID)
		} else {
			sent = true
		}
	}
	if channels.enabled.Push && channels.push != nil {
		subs, err := e.store.GetPushSubscriptions()
		if err != nil {
			e.logger.Error("failed to get push subscriptions", "error", err)
		} else {
			for _, sub := range subs {
				ps := PushSubscription{Endpoint: sub.Endpoint}
				ps.Keys.P256dh = sub.P256dh
				ps.Keys.Auth = sub.Auth
				if err := channels.push.Send(ps, subject, message); err != nil {
					e.logger.Error("failed to send reset-credit grant push", "error", err, "endpoint", sub.Endpoint)
					if strings.Contains(err.Error(), "410") {
						e.store.DeletePushSubscription(sub.Endpoint)
					}
				} else {
					sent = true
				}
			}
		}
	}
	if channels.deliverWebhook(e.logger, WebhookPayload{
		Event:       EventResetCreditGrant,
		Provider:    "codex",
		AccountID:   alert.AccountID,
		AccountName: account,
		Title:       subject,
		Message:     message,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}) {
		sent = true
	}
	return sent
}
