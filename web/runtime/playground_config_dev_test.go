//go:build !myelophone_prod

package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPlaygroundWebSettingsOnlyApplyInDevelopment(t *testing.T) {
	t.Chdir(t.TempDir())
	path := filepath.Join("web", "playground")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "websettings.json"), []byte(`{"ssrStream":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	development := defaultConfig()
	development.Environment = "Development"
	if err := mergePlaygroundConfig(&development); err != nil {
		t.Fatal(err)
	}
	if !development.SSRStream {
		t.Fatal("development did not load playground websettings")
	}

	production := defaultConfig()
	production.Environment = "Production"
	if err := mergePlaygroundConfig(&production); err != nil {
		t.Fatal(err)
	}
	if production.SSRStream {
		t.Fatal("production loaded playground websettings")
	}
}
