package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefusesUnsafeOrWrongSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WORKPOOL_DB", filepath.Join(dir, "t.db"))
	env := filepath.Join(dir, ".env")
	if err := os.WriteFile(env, []byte("WORKPOOL_GROQ_DAILY_REQUESTS=many\nWORKPOOL_GROQ_API_KEY=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKPOOL_GROQ_API_KEY", "")
	t.Setenv("WORKPOOL_GROQ_DAILY_REQUESTS", "")
	_ = os.Unsetenv("WORKPOOL_GROQ_API_KEY")
	_ = os.Unsetenv("WORKPOOL_GROQ_DAILY_REQUESTS")
	for _, c := range []struct {
		args string
		want string
	}{
		{"serve --listen 0.0.0.0:0", "--allow-lan"},
		{"serve --listen :0", "--allow-lan"},
		{"serve --listen [::]:0", "--allow-lan"},
		{"serve --listen 192.168.1.5:0", "--allow-lan"},
		{"serve --tls-cert a.pem", "belong together"},
		{"serve --policy nowhere.yaml", "nowhere.yaml"},
		{"serve --env-file " + env, "WORKPOOL_GROQ_DAILY_REQUESTS"},
		{"serve extra", "unexpected argument"},
		{"key revoke", "needs an ID"},
		{"key --db", "--db needs"},
		{"nonsense", "nonsense"},
	} {
		if err := run(strings.Fields(c.args)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.args, err)
		}
	}
}

func TestManageCommands(t *testing.T) {
	db := filepath.Join(t.TempDir(), "sub", "t.db")
	for _, args := range [][]string{
		{"key", "create", "my", "app", "--db", db},
		{"--db=" + db, "key", "list"},
		{"token", "create", "--db", db},
		{"worker", "list", "--db", db},
		{"admin-key", "reset", "--db", db},
		{"policy"}, {"version"}, {"help"},
	} {
		if err := run(args); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}
