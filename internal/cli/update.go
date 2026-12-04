package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nedanwr/vario/internal/buildinfo"
	"github.com/nedanwr/vario/internal/selfupdate"
	"github.com/nedanwr/vario/internal/service"
)

// Seams for tests.
var (
	currentVersion = buildinfo.CurrentVersion
	updateSource   = func() *selfupdate.Source { return selfupdate.DefaultSource(buildinfo.UserAgent()) }
)

func (a *app) updateCmd() *cobra.Command {
	var version, channel string
	var check, force, noRestart bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update Vario to the newest release and restart the background service",
		Long: `Update replaces this vario executable with the newest release on its channel
(or the version given with --version), downloaded from GitHub Releases and
verified against the release's SHA-256 checksums, as the installers do. The
new executable must run and report the expected version before it replaces
the current one. The configuration and local state are not touched.

If the background service runs this executable, it is restarted afterwards
(after checking its configuration), so that it collects with the new version.

The channel is that of the installed version: stable for a stable release,
beta otherwise. Downgrades are refused, as they are not supported.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runUpdate(cmd.Context(), version, channel, check, force, noRestart)
		},
	}
	f := cmd.Flags()
	f.StringVar(&version, "version", "", "install this version (e.g. v0.1.0-beta.5) instead of the newest one")
	f.StringVar(&channel, "channel", "", "beta or stable (default: the channel of the installed version)")
	f.BoolVar(&check, "check", false, "only report whether an update is available")
	f.BoolVar(&force, "force", false, "reinstall the same version, downgrade, or replace a development build or a symbolic link")
	f.BoolVar(&noRestart, "no-restart", false, "do not restart the background service")
	return cmd
}

func (a *app) runUpdate(ctx context.Context, version, channel string, check, force, noRestart bool) error {
	cur := currentVersion()
	released := selfupdate.IsReleaseTag(cur)
	if !released && !force && !check {
		return withCode(ExitUsage, fmt.Errorf("this vario (version %s) was not installed from a release, so it is not updated; "+
			"rebuild it, reinstall with the installer, or pass --force to replace it with a release", cur))
	}

	if channel == "" {
		channel = selfupdate.ChannelBeta
		if released && !selfupdate.IsPrerelease(cur) {
			channel = selfupdate.ChannelStable
		}
	}
	if channel != selfupdate.ChannelBeta && channel != selfupdate.ChannelStable {
		return withCode(ExitUsage, fmt.Errorf("unknown channel %q (expected beta or stable)", channel))
	}

	src := updateSource()
	target := version
	if target != "" {
		if !strings.HasPrefix(target, "v") {
			target = "v" + target
		}
		if !selfupdate.IsReleaseTag(target) {
			return withCode(ExitUsage, fmt.Errorf("invalid version %q (expected e.g. v0.1.0-beta.5)", version))
		}
	} else {
		var err error
		if target, err = src.Latest(ctx, channel); err != nil {
			return err
		}
	}

	if released {
		switch c := selfupdate.Compare(cur, target); {
		case c == 0 && !force:
			fmt.Fprintf(a.stdout, "Vario %s is up to date.\n", cur)
			return nil
		case c > 0 && !force:
			if check || version == "" {
				fmt.Fprintf(a.stdout, "Vario %s is newer than the newest %s release (%s); nothing to do.\n", cur, channel, target)
				return nil
			}
			return withCode(ExitUsage, fmt.Errorf("the installed Vario %s is newer than %s. Downgrades are not supported (local state may not be readable by older versions); pass --force to install it anyway", cur, target))
		}
	}
	if check {
		fmt.Fprintf(a.stdout, "Vario %s is available (installed: %s). Run `vario update` to install it.\n", target, cur)
		return nil
	}

	exe, err := updateTarget(force)
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		selfupdate.RemoveOld(exe)
	}

	fmt.Fprintf(a.stdout, "Updating Vario %s -> %s\n", cur, target)
	staged := selfupdate.StagePath(exe)
	defer os.Remove(staged)
	if err := src.Download(ctx, target, runtime.GOOS, runtime.GOARCH, staged); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("cannot write to %s: %w; update with the same user that installed Vario", filepath.Dir(exe), err)
		}
		return fmt.Errorf("%w; nothing was changed", err)
	}
	if got, err := reportedVersion(ctx, staged); err != nil || got != target {
		if err == nil {
			err = fmt.Errorf("it reports %q", got)
		}
		return fmt.Errorf("the downloaded vario %s does not run on this system: %v; nothing was changed", target, err)
	}
	if err := selfupdate.Replace(staged, exe); err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	fmt.Fprintf(a.stdout, "Updated Vario %s -> %s at %s\n", cur, target, exe)

	if !noRestart {
		if err := a.restartAfterUpdate(exe); err != nil {
			return err
		}
	}
	fmt.Fprintln(a.stdout, "Run `vario doctor` to check the installation; it says if `vario migrate` is needed.")
	return nil
}

// updateTarget returns the path of the running executable, which the update
// replaces. Symbolic links (as made by package managers) and temporary
// `go run` binaries are refused.
func updateTarget(force bool) (string, error) {
	exe, err := executable()
	if err != nil {
		return "", err
	}
	if fi, err := os.Lstat(exe); err == nil && fi.Mode()&os.ModeSymlink != 0 && !force {
		return "", withCode(ExitUsage, fmt.Errorf("%s is a symbolic link (installed by a package manager?); update Vario the way it was installed, or pass --force to replace the file it points to", exe))
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	if strings.Contains(exe, string(filepath.Separator)+"go-build") {
		return "", withCode(ExitUsage, errors.New("refusing to update a temporary `go run` binary"))
	}
	return exe, nil
}

// reportedVersion runs `exe version --short`.
func reportedVersion(ctx context.Context, exe string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "version", "--short").Output()
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line), nil
}

// restartAfterUpdate restarts the background service if it runs exe. A
// service that runs another executable is left alone.
func (a *app) restartAfterUpdate(exe string) error {
	mgr, err := serviceManager()
	if err != nil {
		if errors.Is(err, service.ErrUnsupported) {
			return nil
		}
		return err
	}
	st, err := mgr.Status()
	if err != nil || !st.Installed {
		return err
	}
	prog, err := mgr.Program()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(prog); err == nil {
		prog = p
	}
	if prog != exe {
		fmt.Fprintf(a.stdout, "The background service runs %s, not this executable, and was not restarted.\n"+
			"To run the updated one instead: %s service install\n", prog, exe)
		return nil
	}
	if _, err := a.restartService(mgr); err != nil {
		return fmt.Errorf("updated, but the background service was not restarted: %w", err)
	}
	fmt.Fprintln(a.stdout, "Restarted the background service.")
	return nil
}
