package dotenv

import (
	"slices"
	"testing"
)

func TestValidateUserEnvKey(t *testing.T) {
	valid := []string{"UPLOAD_TOKEN", "MY_MCP_TOKEN", "_PRIVATE_1", "apiKey2"}
	for _, k := range valid {
		if err := ValidateUserEnvKey(k); err != nil {
			t.Fatalf("expected %q valid, got error: %v", k, err)
		}
	}
	invalid := []string{
		"",
		"1ABC",
		"BAD-KEY",
		"BAD.KEY",
		"PATH",
		"HOME",
		"TMPDIR",
		"WEFT_ISOLATION",
		"LD_PRELOAD",
		"LD_SOMETHING",
		"DYLD_INSERT_LIBRARIES",
		"BASH_ENV",
		"IFS",
	}
	for _, k := range invalid {
		if err := ValidateUserEnvKey(k); err == nil {
			t.Fatalf("expected %q invalid, got nil", k)
		}
	}
}

func TestExpandUserTemplate(t *testing.T) {
	sys := map[string]string{
		"SYS_ONLY": "sys_val",
		"SHARED":   "from_sys",
	}
	sysLookup := func(k string) (string, bool) {
		v, ok := sys[k]
		return v, ok
	}
	userEnv := map[string]string{
		"MY_MCP_TOKEN": "usr_tok_123",
		"SHARED":       "from_user",
	}
	declared := map[string]bool{
		"MY_MCP_TOKEN": true,
		"MISSING_VAR":  true,
	}

	got, missing := ExpandUserTemplate("Bearer $MY_MCP_TOKEN", userEnv, declared, sysLookup)
	if got != "Bearer usr_tok_123" || len(missing) != 0 {
		t.Fatalf("bare $VAR failed: got=%q missing=%v", got, missing)
	}

	got, missing = ExpandUserTemplate("Bearer ${MY_MCP_TOKEN} ${SHARED} ${SYS_ONLY} $UNDECLARED $$MY_MCP_TOKEN $MISSING_VAR", userEnv, declared, sysLookup)
	want := "Bearer usr_tok_123 from_user sys_val $UNDECLARED $MY_MCP_TOKEN "
	if got != want {
		t.Fatalf("mixed expansion mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if !slices.Equal(missing, []string{"MISSING_VAR"}) {
		t.Fatalf("unexpected missing vars: %v", missing)
	}

	if !ReferencesVar("Bearer $MY_MCP_TOKEN", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar true for bare $MY_MCP_TOKEN")
	}
	if !ReferencesVar("Bearer ${MY_MCP_TOKEN:-fallback}", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar true for ${MY_MCP_TOKEN:-fallback}")
	}
	if ReferencesVar("Bearer $MY_MCP_TOKEN_2", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar false for prefix-only match")
	}
	if ReferencesVar("cost $$MY_MCP_TOKEN", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar false for escaped $$")
	}
}
