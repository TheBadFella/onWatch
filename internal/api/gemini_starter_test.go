package api

import (
	"context"
	"strings"
	"testing"
)

func TestGeminiStarterCommand_StripsAPIKeysAndTargetsModel(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "paid-key-must-not-leak")
	t.Setenv("GOOGLE_API_KEY", "paid-google-key-must-not-leak")

	cmd := geminiStarterCommand(context.Background(), "gemini-2.5-pro")
	joinedArgs := strings.Join(cmd.Args, " ")
	if !strings.Contains(joinedArgs, "-p OK?") || !strings.Contains(joinedArgs, "--output-format json") || !strings.Contains(joinedArgs, "-m gemini-2.5-pro") {
		t.Fatalf("unexpected gemini starter args: %v", cmd.Args)
	}
	for _, entry := range cmd.Env {
		if strings.HasPrefix(strings.ToUpper(entry), "GEMINI_API_KEY=") || strings.HasPrefix(strings.ToUpper(entry), "GOOGLE_API_KEY=") {
			t.Fatalf("starter env must strip API keys to prevent paid billing: %s", entry)
		}
	}
}

func TestGeminiClient_StartWindow_Validation(t *testing.T) {
	c := NewGeminiClient("", nil)
	if err := c.StartWindow(context.Background(), "gemini-2.5-pro"); err == nil {
		t.Fatal("expected error when token is empty")
	}
	c.SetToken("tok")
	if err := c.StartWindow(context.Background(), ""); err == nil {
		t.Fatal("expected error when modelID is empty")
	}
}
