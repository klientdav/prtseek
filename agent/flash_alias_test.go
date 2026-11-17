package agent

import "testing"

func TestIsDeepSeekFlashRecognizesStableAlias(t *testing.T) {
	yes := []string{
		"deepseek-v4.1-flash", "deepseek-v4.1-flash-1017", "deepseek-v4-flash",
		"deepseek-flash", "deepseek/deepseek-v4.1-flash", "DeepSeek-V4.1-Flash",
		"deepseek-v4.1-flash-20261001",
	}
	for _, m := range yes {
		if !IsDeepSeekFlash(m) {
			t.Errorf("IsDeepSeekFlash(%q) = false, want true", m)
		}
	}
	no := []string{"deepseek-v4-pro", "deepseek-chat", "gpt-6-luna", "", "foo-123"}
	for _, m := range no {
		if IsDeepSeekFlash(m) {
			t.Errorf("IsDeepSeekFlash(%q) = true, want false", m)
		}
	}
}

// A dated build and its stable alias must report identical capabilities.
func TestFlashCapabilitiesStableVsDated(t *testing.T) {
	a, okA := FlashModelCapabilities("deepseek-v4.1-flash")
	b, okB := FlashModelCapabilities("deepseek-v4.1-flash-1017")
	if !okA || !okB {
		t.Fatalf("both spellings must be recognized: %v %v", okA, okB)
	}
	if a.WorkingContextTokens != b.WorkingContextTokens || a.MaxOutputTokens != b.MaxOutputTokens {
		t.Errorf("capabilities differ: %+v vs %+v", a, b)
	}
	if len(a.ReasoningEfforts) != len(b.ReasoningEfforts) {
		t.Errorf("effort list differs: %v vs %v", a.ReasoningEfforts, b.ReasoningEfforts)
	}
}
