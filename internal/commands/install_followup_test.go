package commands

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// failFollowUpInstall makes every follow-up install fail for the rest of the
// test and returns a counter of how many times install ran.
func failFollowUpInstall(t *testing.T) *int {
	t.Helper()
	orig := followUpInstallFn
	t.Cleanup(func() { followUpInstallFn = orig })
	calls := 0
	followUpInstallFn = func(*cobra.Command, []string, bool, string, bool, string, string, bool, bool) error {
		calls++
		return errors.New("some assets failed to install")
	}
	return &calls
}

func assertFollowUpInstallError(t *testing.T, err error, done string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected the command to fail when the follow-up install fails")
	}
	msg := err.Error()
	if !strings.Contains(msg, done) || !strings.Contains(msg, "follow-up install failed") || !strings.Contains(msg, "some assets failed to install") {
		t.Errorf("error should name the completed change, the failed install and its cause, got %q", msg)
	}
}

func setupVaultWithSkill(t *testing.T, name string) (*TestEnv, string) {
	t.Helper()
	env := NewTestEnv(t)
	vaultDir := env.SetupPathVault()
	env.AddSkillToVault(vaultDir, name, "1.0.0")
	env.WriteFile(filepath.Join(vaultDir, "assets", name, "list.txt"), "1.0.0\n")
	env.WriteLockFile(vaultDir, `
[[assets]]
name = "`+name+`"
version = "1.0.0"
type = "skill"

[assets.source-path]
path = "assets/`+name+`/1.0.0"

[[assets.scopes]]
type = "global"
`)
	env.Chdir(env.MkdirAll(filepath.Join(env.TempDir, "working")))
	return env, vaultDir
}

func TestVaultRemoveYesReturnsErrorWhenInstallFails(t *testing.T) {
	setupVaultWithSkill(t, "gone-skill")
	calls := failFollowUpInstall(t)

	cmd := NewVaultCommand()
	cmd.SetArgs([]string{"remove", "gone-skill", "--yes"})
	cmd.SetOut(&bytes.Buffer{})
	assertFollowUpInstallError(t, cmd.Execute(), "asset removed")
	if *calls != 1 {
		t.Errorf("expected one install, got %d", *calls)
	}
}

func TestVaultRenameYesReturnsErrorWhenInstallFails(t *testing.T) {
	env, vaultDir := setupVaultWithSkill(t, "before-name")
	failFollowUpInstall(t)

	cmd := NewVaultCommand()
	cmd.SetArgs([]string{"rename", "before-name", "after-name", "--yes"})
	cmd.SetOut(&bytes.Buffer{})
	assertFollowUpInstallError(t, cmd.Execute(), "asset renamed")
	// The rename itself is kept.
	env.AssertFileExists(filepath.Join(vaultDir, "assets", "after-name", "metadata.toml"))
}

func TestRemoveYesReturnsErrorWhenInstallFails(t *testing.T) {
	setupVaultWithSkill(t, "old-skill")
	failFollowUpInstall(t)

	cmd := NewRemoveCommand()
	cmd.SetArgs([]string{"old-skill", "--yes"})
	cmd.SetOut(&bytes.Buffer{})
	assertFollowUpInstallError(t, cmd.Execute(), "asset removed")
}

func TestAddRemoteMCPYesReturnsErrorWhenInstallFails(t *testing.T) {
	env := NewTestEnv(t)
	vaultDir := env.SetupPathVault()
	failFollowUpInstall(t)

	cmd := NewAddCommand()
	cmd.SetArgs([]string{"https://example.com/mcp", "--name", "remote-mcp", "--yes"})
	cmd.SetOut(&bytes.Buffer{})
	assertFollowUpInstallError(t, cmd.Execute(), "asset added")
	env.AssertFileExists(filepath.Join(vaultDir, "assets", "remote-mcp", "metadata.toml"))
}

// After an interactive prompt the person sees the printed failure; the
// command itself still succeeds.
func TestRunFollowUpInstallInteractivePrintsAndSucceeds(t *testing.T) {
	failFollowUpInstall(t)

	cmd := &cobra.Command{}
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	cmd.SetOut(&bytes.Buffer{})

	if err := runFollowUpInstall(cmd, newOutputHelper(cmd), "asset added", false); err != nil {
		t.Fatalf("interactive follow-up install should not fail the command: %v", err)
	}
	if !strings.Contains(stderr.String(), "Install failed: some assets failed to install") {
		t.Errorf("expected the failure to be printed, got %q", stderr.String())
	}
}
