package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sleuth-io/sx/v2/internal/asset"
	"github.com/sleuth-io/sx/v2/internal/assets"
	"github.com/sleuth-io/sx/v2/internal/bootstrap"
	"github.com/sleuth-io/sx/v2/internal/clients"
	"github.com/sleuth-io/sx/v2/internal/config"
	"github.com/sleuth-io/sx/v2/internal/gitutil"
	"github.com/sleuth-io/sx/v2/internal/handlers/hook"
	"github.com/sleuth-io/sx/v2/internal/lockfile"
	"github.com/sleuth-io/sx/v2/internal/logger"
	"github.com/sleuth-io/sx/v2/internal/metadata"
	"github.com/sleuth-io/sx/v2/internal/mgmt"
	"github.com/sleuth-io/sx/v2/internal/scope"
	"github.com/sleuth-io/sx/v2/internal/ui"
	"github.com/sleuth-io/sx/v2/internal/ui/components"
	vaultpkg "github.com/sleuth-io/sx/v2/internal/vault"
)

// NewInstallCommand creates the install command
func NewInstallCommand() *cobra.Command {
	var hookMode bool
	var clientID string
	var fixMode bool
	var targetDir string
	var clientsFlag string
	var dryRun bool
	var strict bool

	// Installation targeting flags — when any of these is set together
	// with a positional asset name, sx install enters "set installation
	// target" mode instead of the default "install assets for the current
	// context" mode. These are the same unified, repeatable scope flags
	// `sx add` exposes, resolved by the same code (resolveScopeFromFlags).
	var orgFlag bool
	var repoFlags []string
	var pathFlags []string
	var teamFlags []string
	var userFlags []string
	var botFlags []string
	var replaceScopeFlag bool
	var setTargetYes bool

	cmd := &cobra.Command{
		Use:   "install [asset]",
		Short: "Fetch assets from the configured vault and install them locally",
		Long: `Resolve the vault's manifest for the calling user, fetch every applicable
asset, and install it into the active client's directory (e.g. ~/.claude/).
The resolved lock file is cached under the sx cache directory; older
lock files are rotated with a timestamp so prior installs remain on disk.

Use --target to install as if running from a different directory. This is
useful when you want to install assets for a project without being in
that directory (e.g., Docker sandboxes, CI pipelines).

To set an installation target for an existing asset, pass the asset name
as a positional argument together with one or more scope flags (--org,
--repo, --path, --team, --user, --bot). These are the same scope flags
'sx add' uses: each is repeatable, several may be combined, and the
change is previewed and confirmed (use --yes/-y to skip the prompt).
The named scopes are appended to the asset's existing scope set by
default; pass --replace-scope to make them the complete set instead.
Examples:

  sx install --team platform my-skill
  sx install --team platform --team payments my-skill
  sx install --replace-scope --user alice@example.com my-skill
  sx install --bot python-backend my-skill
  sx install --org my-skill
  sx install --repo https://github.com/acme/infra.git my-skill
  sx install --path https://github.com/acme/infra.git#services/api my-skill

Use --dry-run to preview the resolved asset list for the current
context without downloading or touching client directories — the
equivalent of 'pip freeze' against the vault's manifest.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			targetFlags := scopeFlags{
				Org:     orgFlag,
				Repos:   repoFlags,
				Paths:   pathFlags,
				Teams:   teamFlags,
				Users:   userFlags,
				Bots:    botFlags,
				Replace: replaceScopeFlag,
			}
			if targetFlags.hasTarget() {
				if len(args) != 1 {
					return errors.New("installation target flags require an asset name as a positional argument")
				}
				if dryRun {
					return errors.New("--dry-run cannot be combined with install-target flags")
				}
				return runInstallSetTarget(cmd, args[0], targetFlags, setTargetYes)
			}
			return runInstall(cmd, args, hookMode, clientID, fixMode, targetDir, clientsFlag, dryRun, strict)
		},
	}

	cmd.Flags().BoolVar(&hookMode, "hook-mode", false, "Run in hook mode (outputs JSON for Claude Code)")
	cmd.Flags().StringVar(&clientID, "client", "", "Install to a single client (e.g., 'claude-code')")
	cmd.Flags().BoolVar(&fixMode, "repair", false, "Verify assets are actually installed and fix any discrepancies")
	cmd.Flags().StringVar(&targetDir, "target", "", "Install as if running from this directory")
	cmd.Flags().StringVar(&clientsFlag, "clients", "", "Install to multiple clients (e.g., 'claude-code,cursor')")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show the resolved asset list for the current context and exit without downloading or installing")
	cmd.Flags().BoolVar(&strict, "strict", false, "Treat soft-skipped installs (hook event not supported by client, or a required tool such as the claude CLI missing) as failures (also via SX_STRICT=1)")

	cmd.Flags().BoolVar(&orgFlag, "org", false, "Scope: install org-wide (global, exclusive)")
	cmd.Flags().StringArrayVar(&repoFlags, "repo", nil, "Scope: a repository URL (repeatable)")
	cmd.Flags().StringArrayVar(&pathFlags, "path", nil, "Scope: a repo subpath set (repo_url#path1,path2; repeatable)")
	cmd.Flags().StringArrayVar(&teamFlags, "team", nil, "Scope: every member of a team, by name (the team must exist in the vault; repeatable)")
	cmd.Flags().StringArrayVar(&userFlags, "user", nil, "Scope: a user email, or 'me' (repeatable)")
	cmd.Flags().StringArrayVar(&botFlags, "bot", nil, "Scope: a bot identity, by name (repeatable)")
	cmd.Flags().BoolVar(&replaceScopeFlag, "replace-scope", false, "Replace the asset's whole scope set with the named scopes (default is to append)")
	cmd.Flags().BoolVarP(&setTargetYes, "yes", "y", false, "Skip the scope-change confirmation prompt")

	_ = cmd.Flags().MarkHidden("hook-mode") // Hide from help output since it's internal

	return cmd
}

// findAssetOwningProfile surveys the other active profiles' vaults for
// an asset by name. Returns the first matching profile name, or empty
// when none have it. Used to turn the set-target "not found" error into
// a one-step --profile suggestion. Only called from the error path so
// the identity override is left in whatever state was last set — the
// command is about to terminate either way.
//
// The survey is best-effort: each per-vault lookup gets a short
// timeout (so a typo on a Sleuth profile doesn't hang for the full
// 5-minute install budget), and the loop bails on parent ctx
// cancellation to keep Ctrl-C responsive.
func findAssetOwningProfile(ctx context.Context, assetName string) string {
	configs, _, err := config.LoadActive()
	if err != nil {
		return ""
	}
	defaultName := ""
	if len(configs) > 0 {
		defaultName = configs[0].ProfileName
	}
	for _, cfg := range configs {
		if err := ctx.Err(); err != nil {
			return ""
		}
		if cfg.ProfileName == defaultName {
			continue
		}
		mgmt.SetIdentityOverride(cfg.Identity)
		vault, err := vaultpkg.NewFromConfig(cfg)
		if err != nil {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err = vault.GetAssetDetails(probeCtx, assetName)
		cancel()
		if err == nil {
			return cfg.ProfileName
		}
	}
	return ""
}

// printDryRunPreview writes the resolved asset list for the current
// install context (scope, clients) without any side effects. Format
// mirrors `pip freeze` — one line per asset with name, version, and
// the matched scope — plus a header so the output is self-explanatory
// when piped. When the user has more than one active profile, each
// line gets a `; profile=<name>` suffix so users can see which vault
// each asset came from (and which profiles contributed zero is
// implicit by absence). Single-profile output is left unchanged so
// existing scripts that parse the `pip freeze`-style format keep
// working.
func printDryRunPreview(w io.Writer, assets []*lockfile.Asset, env *installEnvironment, assetOrigin map[string]string, multiActive bool, skips *scopeSkips) {
	if len(assets) == 0 {
		fmt.Fprintln(w, "# No assets resolved for this context.")
		fmt.Fprintln(w, "# Checked clients:", strings.Join(getTargetClientIDs(env.Clients), ", "))
		printDryRunCurrentScope(w, env.CurrentScope)
		printDryRunScopeSkips(w, skips)
		return
	}

	fmt.Fprintln(w, "# sx install --dry-run")
	fmt.Fprintln(w, "# Resolved for:", strings.Join(getTargetClientIDs(env.Clients), ", "))
	printDryRunCurrentScope(w, env.CurrentScope)
	printDryRunScopeSkips(w, skips)
	fmt.Fprintln(w)

	for _, a := range assets {
		scopeDesc := describeAssetScopeForDryRun(a)
		if multiActive {
			origin := assetOrigin[a.Name]
			fmt.Fprintf(w, "%s==%s  # %s; scope=%s; profile=%s\n", a.Name, a.Version, a.Type, scopeDesc, origin)
		} else {
			fmt.Fprintf(w, "%s==%s  # %s; scope=%s\n", a.Name, a.Version, a.Type, scopeDesc)
		}
	}
}

// reportScopeSkips warns about near-miss scope exclusions — skipped
// assets scoped to a repo with the same owner/repo path as the
// current remote but a different host. Ordinary skips (assets scoped
// to other repos, or repo-scoped assets while outside any repo) are
// expected on every install and stay quiet here; --dry-run reports
// the full count. Hook mode is covered by styledOut's silent flag,
// which Warning now honors.
func reportScopeSkips(skips *scopeSkips, styledOut *ui.Output) {
	if n := skips.NearMiss(); n > 0 {
		styledOut.Warning(fmt.Sprintf(
			"%d skipped asset(s) are scoped to a repo with this repo's owner/repo path but a different host; run 'sx install --dry-run' for details", n))
	}
}

// printDryRunCurrentScope prints the caller's context, appending the
// normalized repo form matching actually compares — the fact that
// distinguishes "my SSH alias isn't resolving" from "this asset is
// scoped to another repo" when read next to a near-miss detail line.
func printDryRunCurrentScope(w io.Writer, current *scope.Scope) {
	s := describeCurrentScope(current)
	if s == "" {
		return
	}
	if normalized := scope.NormalizeRepoURL(current.RepoURL); current.RepoURL != "" && normalized != current.RepoURL {
		s += " (" + normalized + ")"
	}
	fmt.Fprintln(w, "# Current scope:", s)
}

// printDryRunScopeSkips notes assets excluded because their scope did
// not match the current context, listing each near-miss with its
// stored scope so a clone whose remote fails to match (wrong URL
// form, different host) is diagnosable from the preview alone.
func printDryRunScopeSkips(w io.Writer, skips *scopeSkips) {
	if n := skips.Skipped(); n > 0 {
		fmt.Fprintf(w, "# %d asset(s) skipped: scope does not match this context\n", n)
	}
	if n := skips.NearMiss(); n > 0 {
		verb := "name"
		if n == 1 {
			verb = "names"
		}
		fmt.Fprintf(w, "# %d of them %s the same owner/repo path as this repo but a different host:\n", n, verb)
		for _, detail := range skips.NearMissDetails() {
			fmt.Fprintf(w, "#   %s\n", detail)
		}
	}
}

// describeCurrentScope renders a short label for the caller's current
// install context (global, a repo URL, or a path within a repo). Empty
// string when the environment has no scope information (rare: happens
// when sx is invoked outside any detected project).
func describeCurrentScope(s *scope.Scope) string {
	if s == nil {
		return ""
	}
	switch s.Type {
	case lockfile.ScopeGlobal:
		return "global"
	case lockfile.ScopeRepo:
		return s.RepoURL
	case lockfile.ScopePath:
		if s.RepoPath != "" {
			return s.RepoURL + "#" + s.RepoPath
		}
		return s.RepoURL
	}
	return ""
}

// describeAssetScopeForDryRun returns a short human-readable scope
// summary for a single asset. "global" means no scope restrictions;
// otherwise the matched repos or path-restricted repos are listed.
func describeAssetScopeForDryRun(a *lockfile.Asset) string {
	if len(a.Scopes) == 0 {
		return "global"
	}
	parts := make([]string, 0, len(a.Scopes))
	for _, s := range a.Scopes {
		if len(s.Paths) == 0 {
			parts = append(parts, s.Repo)
			continue
		}
		parts = append(parts, s.Repo+"#"+strings.Join(s.Paths, ","))
	}
	return strings.Join(parts, ",")
}

// runInstall executes the install command
func runInstall(cmd *cobra.Command, args []string, hookMode bool, hookClientID string, repairMode bool, targetDir string, clientsFlag string, dryRun bool, strict bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// SX_STRICT=1 is equivalent to --strict; --strict wins if both are set.
	if !strict && os.Getenv("SX_STRICT") == "1" {
		strict = true
	}

	log := logger.Get()
	styledOut := ui.NewOutput(cmd.OutOrStdout(), cmd.ErrOrStderr())
	styledOut.SetSilent(hookMode)

	status := components.NewStatus(cmd.OutOrStdout())
	status.SetSilent(hookMode)

	out := newOutputHelper(cmd)
	out.silent = hookMode

	// Validate flag usage
	if hookClientID != "" && clientsFlag != "" {
		return errors.New("cannot use both --client and --clients; choose one")
	}
	if hookClientID != "" && strings.Contains(hookClientID, ",") {
		return errors.New("--client accepts only one client; use --clients for multiple")
	}

	// Unify --client and --clients into effectiveClientsFlag
	// --client accepts exactly 1 client (used by hooks)
	// --clients accepts 1 or more (comma-separated)
	// Both filter clients identically
	effectiveClientsFlag := clientsFlag
	if effectiveClientsFlag == "" {
		effectiveClientsFlag = hookClientID
	}

	// Handle Cursor workspace directory in hook mode
	handleCursorWorkspace(hookMode, effectiveClientsFlag, log)

	// Load every active profile's configuration and fetch their lock files.
	profileLocks, mpc, primaryCfg, cfg, done, err := loadActiveProfilesAndLockFiles(ctx, status, styledOut, repairMode)
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	// Detect environment (git context, scope, clients)
	env, err := detectInstallEnvironment(ctx, cfg, status, targetDir)
	if err != nil {
		return err
	}

	// Filter clients based on --client/--clients flag
	if effectiveClientsFlag != "" {
		env.Clients = filterClientsByFlag(env.Clients, effectiveClientsFlag)
		if len(env.Clients) == 0 {
			return fmt.Errorf("no matching clients found for: %s (valid clients: %s)", effectiveClientsFlag, strings.Join(clients.AllClientIDs(), ", "))
		}
	}

	// Hook mode requires exactly one client to be specified!
	if hookMode {
		if len(env.Clients) != 1 {
			return errors.New("--hook-mode requires exactly one client (use --client=X)")
		}
		log.Info("session started", "client", env.Clients[0].ID())
	}

	// Hook mode fast path check
	if hookMode && checkHookModeFastPath(ctx, env.Clients[0].ID(), out) {
		return nil
	}

	// Filter and resolve assets across every active profile, applying
	// the default-wins / first-active-wins conflict policy. Precedence
	// for "first-active" is whichever profile appears first in
	// profileLocks (already ordered per config.GetActiveProfileNames).
	matcherScope := scope.NewMatcher(env.CurrentScope)
	sortedAssets, assetOrigin, conflicts, skips, err := mergeApplicableAssets(profileLocks, env.Clients, matcherScope)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		reportConflicts(conflicts, mpc.DefaultProfile, styledOut)
	}
	profileMeta := buildProfileMetadata(profileLocks)
	profileOrder := make([]string, 0, len(profileLocks))
	for _, pl := range profileLocks {
		if pl.LockFile != nil {
			profileOrder = append(profileOrder, pl.ProfileName)
		}
	}
	// Lock-file fetches ran in parallel with identity scoped per goroutine
	// via context, so the process-global override was not touched. Set
	// it (and the audit tag) to the primary profile now so any audit
	// events emitted by the rest of the flow attribute correctly. The
	// download step swaps both again per vault group.
	mgmt.SetIdentityOverride(primaryCfg.Identity)
	mgmt.SetAuditProfileTag(primaryCfg.ProfileName)

	// --dry-run: print the resolved asset list and exit before we touch
	// the tracker, download anything, or write to client directories.
	if dryRun {
		printDryRunPreview(cmd.OutOrStdout(), sortedAssets, env, assetOrigin, len(profileOrder) > 1, skips)
		printDryRunSkippedLockAssets(cmd.OutOrStdout(), profileLocks)
		return nil
	}

	reportScopeSkips(skips, styledOut)
	reportSkippedLockAssets(profileLocks, styledOut)

	// Load tracker
	tracker := loadTracker(out)
	targetClientIDs := getTargetClientIDs(env.Clients)

	// In repair mode, verify assets against filesystem and update tracker
	if repairMode {
		repairTracker(ctx, tracker, sortedAssets, env.Clients, env.GitContext, env.CurrentScope, styledOut)
	}

	assetsToInstall := determineAssetsToInstall(tracker, sortedAssets, env.CurrentScope, targetClientIDs, out)

	// Clean up assets that were removed from lock file — but only if every
	// active profile produced a lock file. With multi-active profiles a
	// transient fetch failure on one vault would otherwise look like
	// "every asset from that vault was removed" and trigger wrongful
	// uninstalls. Treat ErrLockFileNotFound (fresh setup) as benign.
	if hadHardFetchFailure(profileLocks) {
		styledOut.Warning("Skipping removed-asset cleanup because one or more profiles failed to fetch.")
	} else {
		cleanupRemovedAssets(ctx, tracker, mpc, sortedAssets, skippedAssetNames(profileLocks), env.GitContext, env.CurrentScope, env.Clients, styledOut)
	}

	// Early exit if nothing to install
	if len(assetsToInstall) == 0 {
		return handleNothingToInstall(ctx, hookMode, tracker, sortedAssets, env, targetClientIDs, profileMeta, profileOrder, primaryCfg.ProfileName, assetOrigin, styledOut, out)
	}

	// Download assets, routing each to its origin profile's vault and
	// swapping the identity/audit overrides per group so attribution
	// matches the originating profile.
	downloadResult, err := downloadAssetsMultiVault(ctx, assetsToInstall, assetOrigin, profileMeta, profileOrder, status, styledOut)
	if err != nil {
		return err
	}
	// Restore primary overrides once downloads complete; remaining flow
	// (install hooks, tracker save, bootstrap) belongs to the primary.
	mgmt.SetIdentityOverride(primaryCfg.Identity)
	mgmt.SetAuditProfileTag(primaryCfg.ProfileName)

	// Install assets to their appropriate locations
	installResult := installAssets(ctx, downloadResult.Downloads, env.GitContext, env.CurrentScope, env.Clients, styledOut, strict)

	// Save new installation state (only for successfully installed assets)
	saveInstallationState(tracker, sortedAssets, assetsToInstall, downloadResult.Downloads, installResult, env.CurrentScope, targetClientIDs, assetOrigin, out)

	// Ensure skills support is configured for all clients (creates local rules files, etc.)
	ensureAssetSupport(ctx, env.Clients, buildInstallScope(env.CurrentScope, env.GitContext), out)

	// Report results
	if err := reportInstallResults(installResult, downloadResult.Downloads, env.CurrentScope, styledOut); err != nil {
		return err
	}

	// Install client-specific hooks (e.g., auto-update, usage tracking)
	// env.Clients is already filtered by --client/--clients flag
	installClientHooks(ctx, env.Clients, profileMeta, profileOrder, primaryCfg.ProfileName, styledOut, out)

	// Log summary
	log.Info("install completed", "installed", len(installResult.Installed), "failed", len(installResult.Failed))

	// If in hook mode and assets were installed, output JSON message
	if hookMode && len(installResult.Installed) > 0 {
		if err := outputHookModeInstallResult(out, installResult, downloadResult.Downloads); err != nil {
			return err
		}
	}

	return nil
}

// loadTracker loads the global tracker
func loadTracker(out *outputHelper) *assets.Tracker {
	tracker, err := assets.LoadTracker()
	if err != nil {
		out.printfErr("Warning: failed to load tracker: %v\n", err)
		log := logger.Get()
		log.Error("failed to load tracker", "error", err)
		return &assets.Tracker{
			Version: assets.TrackerFormatVersion,
			Assets:  []assets.InstalledAsset{},
		}
	}
	return tracker
}

// determineAssetsToInstall finds which assets need to be installed (new or changed)
func determineAssetsToInstall(tracker *assets.Tracker, sortedAssets []*lockfile.Asset, currentScope *scope.Scope, targetClientIDs []string, out *outputHelper) []*lockfile.Asset {
	log := logger.Get()

	var assetsToInstall []*lockfile.Asset
	for _, art := range sortedAssets {
		key := assetKeyForInstall(art, currentScope)
		if tracker.NeedsInstall(key, art.Version, targetClientIDs) {
			// Check for version updates and log them
			if existing := tracker.FindAsset(key); existing != nil && existing.Version != art.Version {
				log.Info("asset version update", "name", art.Name, "old_version", existing.Version, "new_version", art.Version)
			}
			assetsToInstall = append(assetsToInstall, art)
		}
	}

	return assetsToInstall
}

// assetKeyForInstall returns the correct asset key based on whether the asset is global or scoped
func assetKeyForInstall(asset *lockfile.Asset, currentScope *scope.Scope) assets.AssetKey {
	if asset.IsGlobal() {
		return assets.NewAssetKey(asset.Name, scope.TypeGlobal, "", "")
	}
	return assets.NewAssetKey(asset.Name, currentScope.Type, currentScope.RepoURL, currentScope.RepoPath)
}

// cleanupRemovedAssets removes assets that are no longer in the lock file from all clients
func cleanupRemovedAssets(ctx context.Context, tracker *assets.Tracker, mpc *config.MultiProfileConfig, sortedAssets []*lockfile.Asset, skippedNames map[string]bool, gitContext *gitutil.GitContext, currentScope *scope.Scope, targetClients []clients.Client, styledOut *ui.Output) {
	// Find assets in tracker for this scope that are no longer in lock file
	key := assets.NewAssetKey("", currentScope.Type, currentScope.RepoURL, currentScope.RepoPath)
	currentInScope := tracker.FindByScope(key.Repository, key.Path)

	// Also check global assets (not scoped to any repo)
	globalAssets := tracker.FindByScope("", "")

	// Combine both scoped and global assets
	allRelevantAssets := append(currentInScope, globalAssets...)

	lockFileNames := make(map[string]bool)
	for _, art := range sortedAssets {
		lockFileNames[art.Name] = true
	}
	// Assets skipped at fetch time (e.g. an unprocessable source-git
	// ref) are broken, not removed: leave their installs alone rather
	// than turning one bad manifest entry into a fleet-wide uninstall.
	for name := range skippedNames {
		lockFileNames[name] = true
	}

	// A temporary profile selection cannot tell us what disappeared from
	// the other vaults. A normal install still reconciles the persisted set.
	var selected []string
	if config.GetActiveProfileOverride() != "" || os.Getenv("SX_PROFILE") != "" {
		selected = config.GetActiveProfileNames(mpc)
	}

	var removedAssets []assets.InstalledAsset
	for _, installed := range allRelevantAssets {
		if selected != nil {
			owner := installed.Profile
			if owner == "" {
				owner = mpc.DefaultProfile
			}
			if !slices.Contains(selected, owner) {
				continue
			}
		}
		if !lockFileNames[installed.Name] {
			removedAssets = append(removedAssets, installed)
		}
	}

	if len(removedAssets) == 0 {
		return
	}

	styledOut.Newline()
	styledOut.Header(fmt.Sprintf("Cleaning up %d removed asset(s)...", len(removedAssets)))

	// Group assets by scope and uninstall with appropriate scope
	globalAssets, scopedAssets := separateGlobalAndScopedAssets(removedAssets)

	if len(globalAssets) > 0 {
		globalScope := &clients.InstallScope{Type: clients.ScopeGlobal}
		uninstallAssetsWithScope(ctx, globalAssets, globalScope, targetClients, styledOut)
	}

	if len(scopedAssets) > 0 {
		uninstallScope := buildInstallScope(currentScope, gitContext)
		uninstallAssetsWithScope(ctx, scopedAssets, uninstallScope, targetClients, styledOut)
	}

	// Remove from tracker
	for _, removed := range removedAssets {
		tracker.RemoveAsset(removed.Key())
	}
}

// repairTracker verifies assets against the filesystem and updates the tracker to match reality
// This is called when --repair flag is used to fix discrepancies between tracker and actual installation
func repairTracker(ctx context.Context, tracker *assets.Tracker, sortedAssets []*lockfile.Asset, targetClients []clients.Client, gitContext *gitutil.GitContext, currentScope *scope.Scope, styledOut *ui.Output) {
	log := logger.Get()
	styledOut.Header("Repair mode: verifying installed assets...")

	// Track which assets are missing for each client
	var totalMissing int
	var totalOutdated int

	// First, check for version mismatches in the tracker and remove outdated entries
	for _, art := range sortedAssets {
		key := assetKeyForInstall(art, currentScope)
		existing := tracker.FindAsset(key)
		if existing != nil && existing.Version != art.Version {
			styledOut.Warning(fmt.Sprintf("  ↻ %s version mismatch (tracker: %s, lock file: %s)", art.Name, existing.Version, art.Version))
			log.Info("asset version mismatch", "name", art.Name, "tracker_version", existing.Version, "lock_version", art.Version)
			// Remove from tracker so it will be reinstalled with correct version
			tracker.RemoveAsset(key)
			totalOutdated++
		}
	}

	// Verify each asset at its proper install location (based on asset's scope)
	for _, art := range sortedAssets {
		// Get the proper scopes for this asset (may have multiple for path-scoped assets)
		artScopes := buildInstallScopesForAsset(art, gitContext)

		for _, client := range targetClients {
			// Verify this asset at each of its install locations
			for _, artScope := range artScopes {
				results := client.VerifyAssets(ctx, []*lockfile.Asset{art}, artScope)

				for _, result := range results {
					if !result.Installed {
						styledOut.ErrorItem(fmt.Sprintf("%s not installed for %s: %s", result.Asset.Name, client.DisplayName(), result.Message))
						log.Info("asset verification failed", "name", result.Asset.Name, "client", client.ID(), "reason", result.Message)

						// Remove this client from the asset's tracker entry
						key := assetKeyForInstall(result.Asset, currentScope)
						existing := tracker.FindAsset(key)
						if existing != nil {
							// Remove this client from the list
							var updatedClients []string
							for _, c := range existing.Clients {
								if c != client.ID() {
									updatedClients = append(updatedClients, c)
								}
							}

							if len(updatedClients) == 0 {
								// No clients left, remove entirely
								tracker.RemoveAsset(key)
							} else {
								existing.Clients = updatedClients
								tracker.UpsertAsset(*existing)
							}
						}
						totalMissing++
					}
				}
			}
		}
	}

	if totalMissing == 0 && totalOutdated == 0 {
		styledOut.SuccessItem("All assets verified")
	} else {
		if totalOutdated > 0 {
			styledOut.Info(fmt.Sprintf("Found %d outdated assets that will be updated", totalOutdated))
		}
		if totalMissing > 0 {
			styledOut.Info(fmt.Sprintf("Found %d missing assets that will be reinstalled", totalMissing))
		}
	}
	styledOut.Newline()
}

// installAssets installs assets to all detected clients using the orchestrator.
// When strict is true, hook installs that soft-skip due to unsupported events
// are escalated to hard failures (used by --strict / SX_STRICT=1).
func installAssets(ctx context.Context, successfulDownloads []*assets.AssetWithMetadata, gitContext *gitutil.GitContext, currentScope *scope.Scope, targetClients []clients.Client, styledOut *ui.Output, strict bool) *assets.InstallResult {
	styledOut.Header("Installing assets...")

	// Install each asset to its proper scope
	// Global assets go to ~/.claude, repo-scoped assets go to {repoRoot}/.claude
	allResults := make(map[string]clients.InstallResponse)

	for _, download := range successfulDownloads {
		bundle := &clients.AssetBundle{
			Asset:    download.Asset,
			Metadata: download.Metadata,
			ZipData:  download.ZipData,
		}

		// Determine installation scopes based on the ASSET's scope, not current directory
		// Path-scoped assets may have multiple scopes (one per path)
		installScopes := buildInstallScopesForAsset(download.Asset, gitContext)

		// Run installation for this asset at each of its scopes
		for _, installScope := range installScopes {
			results := runMultiClientInstallation(ctx, []*clients.AssetBundle{bundle}, installScope, targetClients)

			// Merge results
			for clientID, resp := range results {
				if existing, ok := allResults[clientID]; ok {
					existing.Results = append(existing.Results, resp.Results...)
					allResults[clientID] = existing
				} else {
					allResults[clientID] = resp
				}
			}
		}
	}

	// Process and report results
	return processInstallationResults(allResults, styledOut, strict)
}

// buildInstallScope creates the installation scope from current context
func buildInstallScope(currentScope *scope.Scope, gitContext *gitutil.GitContext) *clients.InstallScope {
	installScope := &clients.InstallScope{
		Type:    clients.ScopeType(currentScope.Type),
		RepoURL: currentScope.RepoURL,
		Path:    currentScope.RepoPath,
	}

	if gitContext.IsRepo {
		installScope.RepoRoot = gitContext.RepoRoot
	}

	return installScope
}

// buildInstallScopesForAsset creates installation scopes based on the asset's own scope
// Returns multiple scopes for path-scoped assets (one per path)
// Global assets go to ~/.claude, repo-scoped assets go to {repoRoot}/.claude
func buildInstallScopesForAsset(art *lockfile.Asset, gitContext *gitutil.GitContext) []*clients.InstallScope {
	if art.IsGlobal() {
		// Global asset - install to ~/.claude
		return []*clients.InstallScope{{
			Type: clients.ScopeGlobal,
		}}
	}

	// Check if asset has path scopes
	var paths []string
	for _, scope := range art.Scopes {
		if len(scope.Paths) > 0 {
			paths = append(paths, scope.Paths...)
		}
	}

	// If asset has specific paths, create a scope for each path
	if len(paths) > 0 && gitContext.IsRepo {
		var scopes []*clients.InstallScope
		for _, path := range paths {
			scopes = append(scopes, &clients.InstallScope{
				Type:     clients.ScopePath,
				RepoRoot: gitContext.RepoRoot,
				RepoURL:  gitContext.RepoURL,
				Path:     path,
			})
		}
		return scopes
	}

	// Repo-scoped asset - install to repo's .claude directory
	installScope := &clients.InstallScope{
		Type: clients.ScopeRepository,
	}

	if gitContext.IsRepo {
		installScope.RepoRoot = gitContext.RepoRoot
		installScope.RepoURL = gitContext.RepoURL
	}

	return []*clients.InstallScope{installScope}
}

// runMultiClientInstallation executes installation across all clients concurrently
func runMultiClientInstallation(ctx context.Context, bundles []*clients.AssetBundle, installScope *clients.InstallScope, targetClients []clients.Client) map[string]clients.InstallResponse {
	orchestrator := clients.NewOrchestrator(clients.Global())
	return orchestrator.InstallToClients(ctx, bundles, installScope, clients.InstallOptions{}, targetClients)
}

// processInstallationResults processes results from all clients and builds the final result.
// When strict is true, StatusSkipped results that wrap hook.ErrUnsupportedEvent are
// rendered and counted as failures rather than as informational soft skips.
func processInstallationResults(allResults map[string]clients.InstallResponse, styledOut *ui.Output, strict bool) *assets.InstallResult {
	installResult := &assets.InstallResult{
		Installed: []string{},
		Failed:    []string{},
		Errors:    []error{},
	}

	successfullyInstalled := make(map[string]bool)
	// Aggregate unsupported-event hook skips per client so we can emit one
	// summary line ("Gemini: skipped 3 hooks (events not supported: ...)")
	// instead of one ⊘ line per (asset, client) pair.
	type unsupportedSkip struct{ asset, event string }
	unsupportedByClient := make(map[string][]unsupportedSkip)
	// In strict mode, escalated unsupported-event skips don't show up in
	// allResults' Status fields (only in the local `status` rebind), so
	// HasAnyErrors won't detect them. This flag bridges that gap.
	strictSawUnsupported := false

	for clientID, resp := range allResults {
		client, _ := clients.Global().Get(clientID)

		for _, result := range resp.Results {
			status := result.Status
			// In strict mode, escalate unsupported-event soft skips to failures
			// so CI / audit consumers see the same exit code they had before
			// soft skip was introduced. Other StatusSkipped paths (no
			// compatible assets, unsupported asset type) are unaffected —
			// only hook events that *some* client supports but this one
			// doesn't carry the sentinel.
			if strict && status == clients.StatusSkipped && (errors.Is(result.Error, hook.ErrUnsupportedEvent) || errors.Is(result.Error, clients.ErrEnvironmentUnavailable)) {
				status = clients.StatusFailed
				strictSawUnsupported = true
			}

			switch status {
			case clients.StatusSuccess:
				msg := result.AssetName + " → " + client.DisplayName()
				if result.Message != "" {
					msg += " (" + result.Message + ")"
				}
				styledOut.SuccessItem(msg)
				successfullyInstalled[result.AssetName] = true
			case clients.StatusFailed:
				detail := result.Message
				if result.Error != nil {
					detail = result.Error.Error()
				}
				styledOut.ErrorItem(result.AssetName + " → " + client.DisplayName() + ": " + detail)
				installResult.Failed = append(installResult.Failed, result.AssetName)
				if result.Error != nil {
					installResult.Errors = append(installResult.Errors, result.Error)
				}
			case clients.StatusSkipped:
				// Aggregate unsupported-event skips into a per-client summary
				// (rendered after the loop). All other skip reasons keep
				// their per-asset ⊘ line.
				if details, ok := errors.AsType[*hook.UnsupportedEventDetails](result.Error); ok {
					unsupportedByClient[clientID] = append(unsupportedByClient[clientID], unsupportedSkip{
						asset: result.AssetName,
						event: details.Event,
					})
					continue
				}
				if result.AssetName != "" && result.Message != "" {
					styledOut.ListItem("⊘", result.AssetName+" → "+client.DisplayName()+": "+result.Message)
				}
			}
		}
	}

	// Emit one aggregate summary per client that had unsupported-event skips.
	// Sorted client IDs for deterministic output.
	skippedClients := make([]string, 0, len(unsupportedByClient))
	for id := range unsupportedByClient {
		skippedClients = append(skippedClients, id)
	}
	sort.Strings(skippedClients)
	for _, clientID := range skippedClients {
		client, _ := clients.Global().Get(clientID)
		skips := unsupportedByClient[clientID]
		// De-dup events while preserving first-seen order.
		seen := make(map[string]struct{}, len(skips))
		uniqueEvents := make([]string, 0, len(skips))
		for _, s := range skips {
			if _, ok := seen[s.event]; ok {
				continue
			}
			seen[s.event] = struct{}{}
			uniqueEvents = append(uniqueEvents, s.event)
		}
		var label string
		if len(skips) == 1 {
			label = fmt.Sprintf("%s: skipped 1 hook (event not supported: %s)",
				client.DisplayName(), uniqueEvents[0])
		} else {
			label = fmt.Sprintf("%s: skipped %d hooks (events not supported: %s)",
				client.DisplayName(), len(skips), strings.Join(uniqueEvents, ", "))
		}
		styledOut.ListItem("⊘", label)
	}

	// Build list of successfully installed assets
	for name := range successfullyInstalled {
		installResult.Installed = append(installResult.Installed, name)
	}

	// Add error if ANY client failed
	if clients.HasAnyErrors(allResults) || strictSawUnsupported {
		installResult.Errors = append(installResult.Errors, errors.New("installation failed for one or more clients"))
	}

	return installResult
}

// installClientHooks calls InstallHooks on all clients to install client-specific hooks.
// Uses config's BootstrapOptions to determine which options to install.
// Vault-side bootstrap items (session hooks, analytics hooks, MCP servers) are
// gathered from every active profile so multi-active users still get the
// bootstrap surface their non-default vaults publish.
func installClientHooks(ctx context.Context, targetClients []clients.Client, profileMeta map[string]profileMetadata, profileOrder []string, primaryProfile string, styledOut *ui.Output, out *outputHelper) {
	log := logger.Get()

	// Load config to get bootstrap option enable/disable settings.
	mpc, err := config.LoadMultiProfile()
	if err != nil {
		log.Error("failed to load config for bootstrap options", "error", err)
		// Continue with defaults (nil = yes)
		mpc = &config.MultiProfileConfig{}
	}

	// Union vault bootstrap options across every active profile. Swap the
	// identity + audit overrides per vault so any audit-emitting call
	// inside GetBootstrapOptions attributes correctly. Shadowing is
	// reported with the same severity policy as asset conflicts: muted
	// when the default profile wins, warning otherwise.
	vaultOpts := collectActiveVaultBootstrapOptions(ctx, profileMeta, profileOrder, primaryProfile, mpc.DefaultProfile, styledOut)

	for _, client := range targetClients {
		// Gather all options (every active vault + this client)
		var allOpts []bootstrap.Option
		allOpts = append(allOpts, vaultOpts...)
		if clientOpts := client.GetBootstrapOptions(ctx); clientOpts != nil {
			allOpts = append(allOpts, clientOpts...)
		}

		// Filter to enabled options only
		enabledOpts := bootstrap.Filter(allOpts, mpc.GetBootstrapOption)

		if err := client.InstallBootstrap(ctx, enabledOpts); err != nil {
			out.printfErr("Warning: failed to install hooks for %s: %v\n", client.DisplayName(), err)
			log.Error("failed to install client hooks", "client", client.ID(), "error", err)
			// Don't fail the install command if hook installation fails
		}
	}
}

// collectActiveVaultBootstrapOptions visits every active profile's vault
// in the configured order, swapping the process-global identity/audit
// overrides per call, and returns the concatenated options deduplicated
// by Option.Key (first occurrence wins, matching the asset conflict
// policy). The primary profile's overrides are restored before
// returning so the caller's subsequent operations attribute correctly.
func collectActiveVaultBootstrapOptions(ctx context.Context, profileMeta map[string]profileMetadata, profileOrder []string, primaryProfile, defaultProfile string, styledOut *ui.Output) []bootstrap.Option {
	log := logger.Get()
	var allOpts []bootstrap.Option
	seen := make(map[string]string) // key → winning profile name
	for _, name := range profileOrder {
		meta, ok := profileMeta[name]
		if !ok || meta.Vault == nil {
			continue
		}
		mgmt.SetIdentityOverride(meta.Identity)
		mgmt.SetAuditProfileTag(meta.Profile)
		opts := meta.Vault.GetBootstrapOptions(ctx)
		for _, opt := range opts {
			if winner, taken := seen[opt.Key]; taken {
				log.Debug("bootstrap option shadowed by earlier profile", "key", opt.Key, "winner", winner, "shadowed", name)
				if styledOut != nil {
					msg := fmt.Sprintf("bootstrap option %s shadowed: %s wins, %s ignored", opt.Key, winner, name)
					if defaultProfile != "" && winner == defaultProfile {
						styledOut.Muted(msg)
					} else {
						styledOut.Warning(msg)
					}
				}
				continue
			}
			seen[opt.Key] = name
			allOpts = append(allOpts, opt)
		}
	}
	// Restore overrides to the primary profile so the surrounding flow
	// continues attributing audit events correctly. If primary isn't in
	// the metadata (its fetch failed but the install proceeded via
	// partial-failure tolerance), fall back to the first profile that
	// did contribute — never leave the override pointing at whichever
	// profile happened to be last in the loop above.
	restored := false
	if primary, ok := profileMeta[primaryProfile]; ok {
		mgmt.SetIdentityOverride(primary.Identity)
		mgmt.SetAuditProfileTag(primary.Profile)
		restored = true
	}
	if !restored {
		for _, name := range profileOrder {
			if fallback, ok := profileMeta[name]; ok {
				mgmt.SetIdentityOverride(fallback.Identity)
				mgmt.SetAuditProfileTag(fallback.Profile)
				log.Debug("primary profile missing from metadata; restored to fallback", "primary", primaryProfile, "fallback", name)
				restored = true
				break
			}
		}
	}
	if !restored {
		log.Debug("no profiles in metadata to restore overrides", "primary", primaryProfile)
	}
	return allOpts
}

// ensureAssetSupport calls EnsureAssetSupport on all clients to set up local rules files, etc.
func ensureAssetSupport(ctx context.Context, targetClients []clients.Client, scope *clients.InstallScope, out *outputHelper) {
	log := logger.Get()
	for _, client := range targetClients {
		if err := client.EnsureAssetSupport(ctx, scope); err != nil {
			out.printfErr("Warning: failed to ensure asset support for %s: %v\n", client.DisplayName(), err)
			log.Error("failed to ensure asset support", "client", client.ID(), "error", err)
		}
	}
}

// saveInstallationState saves the current installation state to tracker file.
// Assets that failed to download or install are skipped so they will be retried
// on the next install run.
func saveInstallationState(tracker *assets.Tracker, sortedAssets []*lockfile.Asset, assetsToInstall []*lockfile.Asset, downloads []*assets.AssetWithMetadata, installResult *assets.InstallResult, currentScope *scope.Scope, targetClientIDs []string, assetOrigin map[string]string, out *outputHelper) {
	// Build metadata lookup map from downloads
	metadataByName := make(map[string]*assets.AssetWithMetadata)
	for _, d := range downloads {
		metadataByName[d.Asset.Name] = d
	}

	// Build set of assets that were attempted this run
	attemptedNames := make(map[string]bool)
	for _, art := range assetsToInstall {
		attemptedNames[art.Name] = true
	}

	// Build set of successfully installed asset names
	installedNames := make(map[string]bool)
	if installResult != nil {
		for _, name := range installResult.Installed {
			installedNames[name] = true
		}
	}

	for _, art := range sortedAssets {
		// If this asset was attempted in this run, only save it if it succeeded.
		// Assets that failed to download or install should not be marked as installed
		// so they will be retried on the next run.
		if attemptedNames[art.Name] && !installedNames[art.Name] {
			continue
		}

		key := assetKeyForInstall(art, currentScope)

		// Stamp the profile that installed this asset, taken from assetOrigin
		// (the merge winner). The lookup is "" when the winner is the default
		// (unnamed) profile or the asset isn't in the merge map; in that case
		// keep the profile already recorded rather than blanking it.
		profile := assetOrigin[art.Name]
		if profile == "" {
			if existing := tracker.FindAsset(key); existing != nil {
				profile = existing.Profile
			}
		}

		installed := assets.InstalledAsset{
			Name:       art.Name,
			Version:    art.Version,
			Type:       art.Type.Key,
			Repository: key.Repository,
			Path:       key.Path,
			Profile:    profile,
			Clients:    targetClientIDs,
		}

		// Extract type-specific config from metadata
		if download, ok := metadataByName[art.Name]; ok && download.Metadata != nil {
			installed.Config = extractAssetConfig(art.Type, download.Metadata)
		}

		tracker.UpsertAsset(installed)
	}

	if err := assets.SaveTracker(tracker); err != nil {
		out.printfErr("Warning: failed to save installation state: %v\n", err)
		log := logger.Get()
		log.Error("failed to save tracker", "error", err)
	}
}

// extractAssetConfig extracts type-specific config from metadata that should be persisted
func extractAssetConfig(assetType asset.Type, meta *metadata.Metadata) map[string]string {
	config := make(map[string]string)

	switch assetType {
	case asset.TypeClaudeCodePlugin:
		if meta.ClaudeCodePlugin != nil && meta.ClaudeCodePlugin.Marketplace != "" {
			config["marketplace"] = meta.ClaudeCodePlugin.Marketplace
		}
	}

	if len(config) == 0 {
		return nil
	}
	return config
}

// filterClientsByConfig returns clients that should receive assets based on config.
// It filters out force-disabled clients from the detected list.
func filterClientsByConfig(cfg *config.Config, detectedClients []clients.Client) []clients.Client {
	var filtered []clients.Client
	for _, client := range detectedClients {
		// Skip if force-disabled
		if cfg.IsClientForceDisabled(client.ID()) {
			continue
		}
		filtered = append(filtered, client)
	}
	return filtered
}
