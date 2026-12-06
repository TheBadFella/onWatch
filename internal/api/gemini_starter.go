package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// StartWindow sends one minimal headless prompt through the Gemini CLI using
// the local OAuth session (without API key env vars) to open a 24h window.
func (c *GeminiClient) StartWindow(ctx context.Context, modelID string) error {
	if c == nil || c.getToken() == "" {
		return errors.New("Gemini OAuth token is unavailable")
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return errors.New("Gemini starter model ID is required")
	}

	reqCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	cmd := geminiStarterCommand(reqCtx, modelID)
	output, err := cmd.Output()
	if reqCtx.Err() != nil {
		return reqCtx.Err()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("Gemini CLI is required on the onWatch daemon's PATH")
	}
	if err != nil {
		return errors.New("Gemini CLI did not complete the starter prompt")
	}

	var result struct {
		Response string          `json:"response"`
		Error    json.RawMessage `json:"error"`
	}
	if json.Unmarshal(output, &result) != nil || (len(result.Error) > 0 && string(result.Error) != "null") || strings.TrimSpace(result.Response) == "" {
		return errors.New("Gemini CLI did not return a successful starter result")
	}
	return nil
}

func geminiStarterCommand(ctx context.Context, modelID string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "gemini", "-p", "OK?", "--output-format", "json", "-m", modelID)
	cmd.WaitDelay = 2 * time.Second
	// Keep OS, home/XDG (OAuth creds), and proxy settings while stripping API key
	// variables so the starter cannot silently bill a pay-as-you-go API key.
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT",
			"TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
			"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS":
			cmd.Env = append(cmd.Env, entry)
		}
	}
	return cmd
}
