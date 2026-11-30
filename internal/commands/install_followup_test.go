package commands

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/sleuth-io/sx/v2/internal/clients"
	"github.com/sleuth-io/sx/v2/internal/config"
	"github.com/sleuth-io/sx/v2/internal/ui/components"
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

// A machine with no AI coding clients has nothing to install into, so a
// --yes follow-up install there must not fail the command.
func TestRunFollowUpInstallNoClientsIsNotAFailure(t *testing.T) {
	orig := followUpInstallFn
	t.Cleanup(func() { followUpInstallFn = orig })
	followUpInstallFn = func(*cobra.Command, []string, bool, string, bool, string, string, bool, bool) error {
		return fmt.Errorf("detect: %w", errNoClientsDetected)
	}

	cmd := &cobra.Command{}
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})

	if err := runFollowUpInstall(cmd, newOutputHelper(cmd), "asset removed", true); err != nil {
		t.Fatalf("no clients should not fail a --yes follow-up install: %v", err)
	}
	if !strings.Contains(stdout.String(), "Nothing to install on this machine") {
		t.Errorf("expected a note that there is nothing to install, got %q", stdout.String())
	}
}

func TestNoInstallSkipsFollowUpInstall(t *testing.T) {
	tests := []struct {
		name string
		cmd  func() *cobra.Command
		args []string
	}{
		{"vault remove", NewVaultCommand, []string{"remove", "skip-skill", "--yes", "--no-install"}},
		{"vault rename", NewVaultCommand, []string{"rename", "skip-skill", "renamed-skill", "--yes", "--no-install"}},
		{"remove", NewRemoveCommand, []string{"skip-skill", "--yes", "--no-install"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupVaultWithSkill(t, "skip-skill")
			calls := failFollowUpInstall(t)

			cmd := tt.cmd()
			cmd.SetArgs(tt.args)
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("--no-install should skip the install and succeed: %v", err)
			}
			if *calls != 0 {
				t.Errorf("expected no install with --no-install, got %d", *calls)
			}
			if !strings.Contains(stdout.String(), "Run 'sx install' when ready") {
				t.Errorf("expected a hint to run install later, got %q", stdout.String())
			}
		})
	}
}

func writeSourceSkill(t *testing.T, env *TestEnv, name string) string {
	t.Helper()
	sourceDir := env.MkdirAll(filepath.Join(env.TempDir, "source-"+name))
	env.WriteFile(filepath.Join(sourceDir, "metadata.toml"), `[asset]
name = "`+name+`"
type = "skill"
description = "A test skill"

[skill]
prompt-file = "SKILL.md"
`)
	env.WriteFile(filepath.Join(sourceDir, "SKILL.md"), "You are a test skill")
	return sourceDir
}

// Issue 243: `sx add --yes` printed "Install failed" and still exited 0, so a
// script could not tell that the asset it just added does not install.
func TestAddYesReturnsErrorWhenInstallFails(t *testing.T) {
	env := NewTestEnv(t)
	vaultDir := env.SetupPathVault()
	sourceDir := writeSourceSkill(t, env, "exit-skill")
	failFollowUpInstall(t)

	addCmd := NewAddCommand()
	addCmd.SetArgs([]string{sourceDir, "--yes"})
	addCmd.SetOut(&bytes.Buffer{})
	assertFollowUpInstallError(t, addCmd.Execute(), "asset added")
	// The add itself happened; only the install failed.
	env.AssertFileExists(filepath.Join(vaultDir, "assets", "exit-skill", "metadata.toml"))
}

func TestAddYesSucceedsWhenInstallSucceeds(t *testing.T) {
	env := NewTestEnv(t)
	env.SetupPathVault()
	sourceDir := writeSourceSkill(t, env, "ok-skill")

	orig := followUpInstallFn
	t.Cleanup(func() { followUpInstallFn = orig })
	calls := 0
	followUpInstallFn = func(*cobra.Command, []string, bool, string, bool, string, string, bool, bool) error {
		calls++
		return nil
	}

	addCmd := NewAddCommand()
	addCmd.SetArgs([]string{sourceDir, "--yes"})
	addCmd.SetOut(&bytes.Buffer{})
	if err := addCmd.Execute(); err != nil {
		t.Fatalf("add should succeed when the install succeeds: %v", err)
	}
	if calls != 1 {
		t.Errorf("expected one install after add, got %d", calls)
	}
}

// Re-adding identical content only updates scope, so the error says so.
func TestAddYesIdenticalContentNamesScopeUpdate(t *testing.T) {
	env := NewTestEnv(t)
	env.SetupPathVault()
	sourceDir := writeSourceSkill(t, env, "same-skill")

	first := NewAddCommand()
	first.SetArgs([]string{sourceDir, "--yes", "--no-install"})
	first.SetOut(&bytes.Buffer{})
	if err := first.Execute(); err != nil {
		t.Fatalf("first add failed: %v", err)
	}

	failFollowUpInstall(t)
	second := NewAddCommand()
	second.SetArgs([]string{sourceDir, "--yes"})
	second.SetOut(&bytes.Buffer{})
	assertFollowUpInstallError(t, second.Execute(), "asset scope updated")
}

// Clients detected but all disabled in config also leave nothing to install.
func TestDetectTargetClientsAllDisabledIsNoClients(t *testing.T) {
	registry := clients.Global()
	detected := registry.DetectInstalled()
	if len(detected) == 0 {
		t.Skip("no AI clients detected on this machine")
	}
	var disabled []string
	for _, c := range detected {
		disabled = append(disabled, c.ID())
	}
	cfg := &config.Config{ForceDisabledClients: disabled}

	_, err := detectTargetClients(cfg, components.NewStatus(&bytes.Buffer{}))
	if !errors.Is(err, errNoClientsDetected) {
		t.Fatalf("expected errNoClientsDetected when every client is disabled, got %v", err)
	}
}
