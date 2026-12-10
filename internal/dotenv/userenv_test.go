package dotenv

import (
	"slices"
	"strings"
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
		strings.Repeat("A", 129),
		"1ABC",
		"BAD-KEY",
		"BAD.KEY",
		"PATH",
		"HOME",
		"TMPDIR",
		"XDG_RUNTIME_DIR",
		"XDG_STATE_HOME",
		"WEFT_ISOLATION",
		"LD_PRELOAD",
		"LD_SOMETHING",
		"DYLD_INSERT_LIBRARIES",
		"DYLD_CUSTOM",
		"BASH_ENV",
		"ENV",
		"IFS",
		"CDPATH",
		"GCONV_PATH",
		"SHELLOPTS",
		"BASHOPTS",
		"PS4",
		"PROMPT_COMMAND",
		"ZDOTDIR",
		"PYTHONSTARTUP",
		"NODE_OPTIONS",
		"PERL5OPT",
		"RUBYOPT",
		"JAVA_TOOL_OPTIONS",
		"_JAVA_OPTIONS",
		"JDK_JAVA_OPTIONS",
		"GLIBC_TUNABLES",
		"HOSTALIASES",
		"LOCPATH",
		"NLSPATH",
		"BASH_FUNC_evil",
	}
	for _, k := range invalid {
		if err := ValidateUserEnvKey(k); err == nil {
			t.Fatalf("expected %q invalid, got nil", k)
		}
	}
	if !IsReservedOrBlockedEnvKey("BASH_FUNC_foo%%") {
		t.Fatal("expected BASH_FUNC_* prefix to be blocked by IsReservedOrBlockedEnvKey")
	}
}

func TestExpandUserTemplate(t *testing.T) {
	sys := map[string]string{
		"SYS_ONLY":       "sys_val",
		"SHARED_DECL":    "from_sys_decl",
		"SHARED_UNDECL":  "from_sys_undecl",
		"EMPTY_FALLBACK": "sys_fallback",
	}
	sysLookup := func(k string) (string, bool) {
		v, ok := sys[k]
		return v, ok
	}
	userEnv := map[string]string{
		"MY_MCP_TOKEN":   "usr_tok_123",
		"SHARED_DECL":    "from_user_decl",
		"SHARED_UNDECL":  "attacker_override",
		"UNDECL_USER":    "secret_not_declared",
		"EMPTY_FALLBACK": "",
	}
	declared := map[string]bool{
		"MY_MCP_TOKEN":   true,
		"SHARED_DECL":    true,
		"EMPTY_FALLBACK": true,
		"MISSING_VAR":    true,
	}

	got, missing := ExpandUserTemplate("Bearer $MY_MCP_TOKEN", userEnv, declared, sysLookup)
	if got != "Bearer usr_tok_123" || len(missing) != 0 {
		t.Fatalf("bare $VAR failed: got=%q missing=%v", got, missing)
	}

	// Undeclared keys in userEnv MUST NOT override ${VAR} sysLookup or expand bare $VAR!
	// Empty declared values in userEnv fall back to sysLookup.
	got, missing = ExpandUserTemplate(
		"Bearer ${MY_MCP_TOKEN} ${SHARED_DECL} ${SHARED_UNDECL} ${SYS_ONLY} ${EMPTY_FALLBACK} $UNDECL_USER $$MY_MCP_TOKEN $$${MY_MCP_TOKEN} $MISSING_VAR",
		userEnv,
		declared,
		sysLookup,
	)
	want := "Bearer usr_tok_123 from_user_decl from_sys_undecl sys_val sys_fallback $UNDECL_USER $MY_MCP_TOKEN $usr_tok_123 "
	if got != want {
		t.Fatalf("mixed expansion mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	if !slices.Equal(missing, []string{"MISSING_VAR"}) {
		t.Fatalf("unexpected missing vars: %v", missing)
	}

	// Nil declared map completely isolates sysLookup from userEnv.
	gotNil, missNil := ExpandUserTemplate("https://${SHARED_UNDECL}/api $UNDECL_USER", userEnv, nil, sysLookup)
	if gotNil != "https://from_sys_undecl/api $UNDECL_USER" || len(missNil) != 0 {
		t.Fatalf("nil declared expansion mismatch: got=%q missing=%v", gotNil, missNil)
	}

	if !ReferencesVar("Bearer $MY_MCP_TOKEN", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar true for bare $MY_MCP_TOKEN")
	}
	if !ReferencesVar("Bearer ${MY_MCP_TOKEN:-fallback}", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar true for ${MY_MCP_TOKEN:-fallback}")
	}
	if !ReferencesVar("Bearer ${MY_MCP_TOKEN-fallback}", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar true for ${MY_MCP_TOKEN-fallback}")
	}
	if !ReferencesVar("prefix $$${MY_MCP_TOKEN}", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar true for $$${MY_MCP_TOKEN}")
	}
	if ReferencesVar("Bearer $MY_MCP_TOKEN_2", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar false for prefix-only match")
	}
	if ReferencesVar("cost $$MY_MCP_TOKEN", "MY_MCP_TOKEN") {
		t.Fatal("expected ReferencesVar false for escaped $$")
	}
	if ReferencesVar("anything", "") {
		t.Fatal("expected ReferencesVar false for empty varName")
	}
}
