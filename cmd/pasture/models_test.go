package main_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/dayvidpham/pasture/internal/dbconn"
	"github.com/stretchr/testify/require"
)

func TestCLI_ModelsRootOfflineAllowanceAndRegistration(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	badDB := filepath.Join(home, "not-a-directory")
	require.NoError(t, os.WriteFile(badDB, []byte("not a store"), 0o600))
	badDB = filepath.Join(badDB, "never.db")
	help := runCLIWithHome(t, home, "--db", badDB, "--help")
	require.Zero(t, help.exitCode, help.stderr)
	require.Contains(t, commandNames(help.stdout), "models")
	for _, verb := range []string{"allow", "refresh"} {
		out := runCLIWithHome(t, home, "models", verb, "--help")
		require.Zero(t, out.exitCode, out.stderr)
		require.Contains(t, out.stdout, "--format")
	}
	for _, pair := range [][2]string{{"openai", "gpt-6.1-sol-ultrafast"}, {"new-provider", "openai/gpt-5"}} {
		args := []string{"--db", badDB, "models", "allow", "--provider", pair[0], "--model", pair[1], "--format", "json"}
		out := runCLIWithHome(t, home, args...)
		require.Zero(t, out.exitCode, out.stderr)
		var allowed map[string]string
		require.NoError(t, json.Unmarshal([]byte(out.stdout), &allowed))
		require.Equal(t, "allow", allowed["operation"])
		require.Equal(t, pair[0], allowed["provider"])
		require.Equal(t, pair[1], allowed["model"])
		require.FileExists(t, allowed["path"])
		require.Zero(t, runCLIWithHome(t, home, args...).exitCode, "allow is idempotent")
		db := filepath.Join(home, "tasks.db")
		args = []string{"--db", db, "task", "agents", "register", "ml", "--namespace", "fixture", "--role", "architect", "--provider", pair[0], "--model", pair[1], "--format", "json"}
		out = runCLIWithHome(t, home, args...)
		require.Zero(t, out.exitCode, out.stderr)
		var agent map[string]any
		require.NoError(t, json.Unmarshal([]byte(out.stdout), &agent))
		require.Contains(t, agent["agentId"], "fixture/")
		dup := runCLIWithHome(t, home, args...)
		require.Equal(t, 1, dup.exitCode)
		require.Contains(t, dup.stderr, agent["agentId"])
	}
	out := runCLIWithHome(t, home, "--db", badDB, "models", "allow", "--provider", "openrouter", "--model", "openai/gpt-5#high")
	require.Equal(t, 1, out.exitCode)
	require.Contains(t, out.stderr, "cannot store execution variants")
	require.NoFileExists(t, badDB)

	out = runCLIWithHome(t, home, "--db", badDB, "task", "agents", "register", "ml",
		"--namespace", "fixture", "--role", "human", "--provider", "new-provider", "--model", "openai/gpt-5")
	require.Equal(t, 1, out.exitCode)
	require.Contains(t, out.stderr, `"human" isn't a recognised role for a machine-learning agent`)
	require.NoFileExists(t, badDB)
}

func TestCLI_ModelsRequestedOnlyPersistenceDespiteUnrelatedAllowance(t *testing.T) {
	t.Parallel()
	home := t.TempDir()

	unrelated := runCLIWithHome(t, home, "models", "allow", "--provider", "unrelated-provider", "--model", "unrelated-model", "--format", "json")
	require.Zero(t, unrelated.exitCode, unrelated.stderr)
	var allowed map[string]string
	require.NoError(t, json.Unmarshal([]byte(unrelated.stdout), &allowed))
	allowDir := filepath.Dir(allowed["path"])
	require.NoError(t, os.WriteFile(filepath.Join(allowDir, "unrelated-malformed.json"), []byte("{not-json"), 0o600))

	target := runCLIWithHome(t, home, "models", "allow", "--provider", "new-provider", "--model", "openai/gpt-5", "--format", "json")
	require.Zero(t, target.exitCode, target.stderr)

	db := filepath.Join(home, "tasks.db")
	openStore := func() {
		out := runCLIWithHome(t, home, "--db", db, "task", "list", "--format", "json")
		require.Zero(t, out.exitCode, out.stderr)
	}
	openStore() // Initialize the schema and Pasture's built-in actors.
	openStore() // Establish the verified baseline after first-open writes.
	ro, err := dbconn.OpenReadOnlyDB(db)
	require.NoError(t, err)
	defer ro.Close()
	const verificationCount = `SELECT verified_count FROM provenance_verified_store WHERE id = 1`
	var baseline, after int
	require.NoError(t, ro.QueryRow(verificationCount).Scan(&baseline))
	var current bool
	require.NoError(t, ro.QueryRow(`SELECT generation = (SELECT sum(generation) FROM provenance_table_generation) FROM provenance_verified_store WHERE id = 1`).Scan(&current))
	require.True(t, current, "the fixture must be verified-current before registration")
	args := []string{"--db", db, "task", "agents", "register", "ml", "--namespace", "fixture", "--role", "architect", "--provider", "new-provider", "--model", "openai/gpt-5", "--format", "json"}
	out := runCLIWithHome(t, home, args...)
	require.Zero(t, out.exitCode, out.stderr)
	var agent map[string]any
	require.NoError(t, json.Unmarshal([]byte(out.stdout), &agent))
	agentID, _ := agent["agentId"].(string)
	require.Contains(t, agentID, "fixture/")
	require.NoError(t, ro.QueryRow(verificationCount).Scan(&after))
	require.Equal(t, baseline, after, "initial registration must not run whole-store verification")
	require.NoError(t, ro.QueryRow(`SELECT generation = (SELECT sum(generation) FROM provenance_table_generation) FROM provenance_verified_store WHERE id = 1`).Scan(&current))
	require.True(t, current, "registration must keep the verified ledger current")

	dup := runCLIWithHome(t, home, args...)
	require.Equal(t, 1, dup.exitCode)
	require.Contains(t, dup.stderr, agentID)
	require.Contains(t, dup.stderr, "--author "+agentID)
	require.NoError(t, ro.QueryRow(verificationCount).Scan(&after))
	require.Equal(t, baseline, after, "registration and its normal next open must not run whole-store verification")

	var targetCount int
	require.NoError(t, ro.QueryRow(
		`SELECT COUNT(*) FROM ml_models m JOIN providers p ON p.id = m.provider_id WHERE p.name = ? AND m.name = ?`,
		"new-provider", "openai/gpt-5",
	).Scan(&targetCount))
	require.Equal(t, 1, targetCount)

	var unrelatedCount int
	require.NoError(t, ro.QueryRow(
		`SELECT COUNT(*) FROM providers WHERE name = ?`,
		"unrelated-provider",
	).Scan(&unrelatedCount))
	require.Zero(t, unrelatedCount, "unrelated allowed provider must not be persisted")
}
