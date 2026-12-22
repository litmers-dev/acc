package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestPresetRequiresScopedLogin(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ACC_TOKEN", "")
	t.Setenv("ACC_ORG_ID", "org-a")
	if err := saveConfig(authConfig{API: "https://example.org", Token: "fixture-only"}); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	rc := run([]string{"--json", "preset", "status", "--api", "https://127.0.0.1", "--sandbox", "sbx-abcdefghij", strings.Repeat("a", 32)}, nil, &out, &diag)
	if rc == 0 || out.Len() != 0 || !strings.Contains(diag.String(), "not authenticated") || strings.Contains(diag.String(), "fixture-only") {
		t.Fatal("saved login must remain scoped to its origin")
	}
}
