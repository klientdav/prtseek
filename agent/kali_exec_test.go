package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestClassifyKaliSSHResultReportsTimeoutAfterProcessKill(t *testing.T) {
	got, err := classifyKaliSSHResult(nil, errors.New("exit status 1"), context.DeadlineExceeded)
	if err == nil || !strings.Contains(err.Error(), "SSH 执行超时") {
		t.Fatalf("error = %v, want execution timeout", err)
	}
	if strings.Contains(err.Error(), "SSH 连接失败") {
		t.Fatalf("timeout was misreported as a connection failure: %v", err)
	}
	if got != "" {
		t.Fatalf("output = %q, want empty", got)
	}
}

func TestClassifyKaliSSHResultKeepsUserCancelDistinct(t *testing.T) {
	_, err := classifyKaliSSHResult(nil, errors.New("signal: killed"), context.Canceled)
	if err == nil || !strings.Contains(err.Error(), "SSH 执行已取消") {
		t.Fatalf("error = %v, want cancellation", err)
	}
	if strings.Contains(err.Error(), "超时") || strings.Contains(err.Error(), "连接失败") {
		t.Fatalf("cancellation was misclassified: %v", err)
	}
}
