package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/smitt14ua/zeus/internal/protocol"
)

// Every command reachable through a scope must have a registered handler.
func TestBuildExecutor_RegistersAllScopedCommands(t *testing.T) {
	exec := buildExecutor()
	allowed := protocol.ResolveScopes(append([]string{protocol.ScopeAll}, protocol.AllScopes...))
	if !allowed[protocol.CmdSystemReboot] {
		t.Fatalf("expected %s among scoped commands", protocol.CmdSystemReboot)
	}
	for cmd := range allowed {
		if !exec.Has(cmd) {
			t.Errorf("command %q is in a scope but has no registered handler", cmd)
		}
	}
}

func TestResolveAgentToken(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "token")
	if err := os.WriteFile(file, []byte("  from-file\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "ZEUS_TOKEN" {
				return v
			}
			return ""
		}
	}

	tests := []struct {
		name, flag, file, env string
		want                  string
		wantErr               bool
	}{
		{name: "flag", flag: "from-flag", env: "from-env", want: "from-flag"},
		{name: "file", file: file, env: "from-env", want: "from-file"},
		{name: "env", env: " from-env ", want: "from-env"},
		{name: "none", wantErr: true},
		{name: "flag and file", flag: "x", file: file, wantErr: true},
		{name: "missing file", file: filepath.Join(dir, "nope"), env: "from-env", wantErr: true},
		{name: "empty file", file: empty, env: "from-env", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveAgentToken(tt.flag, tt.file, env(tt.env))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("token = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnvTrue(t *testing.T) {
	for v, want := range map[string]bool{
		"1": true, "true": true, "TRUE": true, " yes ": true, "on": true,
		"": false, "0": false, "false": false, "no": false, "2": false,
	} {
		if got := envTrue(v); got != want {
			t.Errorf("envTrue(%q) = %v, want %v", v, got, want)
		}
	}
}
