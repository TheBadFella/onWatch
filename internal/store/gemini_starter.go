package store

import (
	"context"
	"strconv"
	"time"
)

const geminiStarterNextAtPrefix = "gemini_starter_next_at:"

// GeminiStarterRetryAt returns when the next Gemini starter attempt is allowed
// for the given model family.
func (s *Store) GeminiStarterRetryAt(family string) (time.Time, error) {
	raw, err := s.GetSetting(geminiStarterNextAtPrefix + family)
	if err != nil || raw == "" {
		return time.Time{}, err
	}
	unix, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(unix, 0), nil
}

// ClaimGeminiStarter atomically reserves a starter attempt for a Gemini family
// before invoking the CLI, preventing duplicate sends across restarts.
func (s *Store) ClaimGeminiStarter(ctx context.Context, family string, now, until time.Time) (bool, error) {
	key := geminiStarterNextAtPrefix + family
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
		WHERE CAST(settings.value AS INTEGER) <= ?
	`, key, until.Unix(), now.Unix())
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

// SetGeminiStarterRetry shortens a reservation after a failed starter prompt.
func (s *Store) SetGeminiStarterRetry(ctx context.Context, family string, reservedUntil, retryAt time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE settings SET value = ? WHERE key = ? AND CAST(value AS INTEGER) = ?",
		retryAt.Unix(), geminiStarterNextAtPrefix+family, reservedUntil.Unix())
	return err
}
