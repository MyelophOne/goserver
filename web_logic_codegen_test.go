//go:build !myelophone_prod

package goserver

import (
	"strings"
	"testing"
)

func TestRunWebCLIRejectsAuditInProduction(t *testing.T) {
	previous := AppEnv
	AppEnv = "prod"
	t.Cleanup(func() { AppEnv = previous })
	if err := RunWebCLI([]string{"audit"}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("RunWebCLI() error = %v, want production-disabled error", err)
	}
}
