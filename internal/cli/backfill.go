package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/nedanwr/vario/internal/collector"
	"github.com/nedanwr/vario/internal/config"
	"github.com/nedanwr/vario/internal/privacy"
	"github.com/nedanwr/vario/internal/spool"
)

func (a *app) backfillCmd() *cobra.Command {
	var source string
	var force, noDeliver bool
	cmd := &cobra.Command{
		Use:   "backfill --source <t3code|claudecode|codex>",
		Short: "Import existing historical data from a source",
		Long: `Backfill reads a consistent snapshot of the source's current state and its
event history into the local spool, records the snapshot boundary as the
incremental cursor, and then delivers the spool to ClickHouse. For Claude
Code it reads every session transcript (and subagent transcript), for Codex
every session rollout (active, archived and compressed) except those of
threads run by T3 Code, which are collected from T3 Code (even when that
source is disabled); later runs read only what was appended since.

Backfill is idempotent. Records already queued for the configured destination
with identical content are skipped; --force re-sends everything. Cursors and
fingerprints are kept per destination, so a new destination always receives
a full backfill. If ClickHouse is unreachable, data stays spooled and is
delivered later by 'vario run' (exit code 3).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !config.SupportedSource(source) {
				return withCode(ExitUsage, fmt.Errorf("unsupported source %q (supported: %s)", source, supportedList()))
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			if _, ok := cfg.Source(source); !ok {
				return withCode(ExitUsage, fmt.Errorf("source %q is not configured; run `vario sources add %s`", source, source))
			}
			policy, err := privacy.New(cfg.Privacy)
			if err != nil {
				return withCode(ExitUsage, err)
			}
			srcs, _ := buildSources(cfg, policy, source)
			src := srcs[0]
			defer src.Close()

			store, err := openStore(cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			lctx, release, err := collector.Lease(ctx, store, "backfill", 0)
			if errors.Is(err, spool.ErrLeaseHeld) {
				return fmt.Errorf("%w; the running collector backfills new sources automatically (stop it to run a manual backfill)", err)
			}
			if err != nil {
				return err
			}
			defer release()
			ctx = lctx

			client, err := newClient(cfg)
			if err != nil {
				return withCode(ExitUsage, err)
			}
			log := a.logger(a.stderr, cfg.Collector.LogLevel)
			for _, w := range legacyWarnings(cfg) {
				log.Warn(w)
			}
			c := newCollector(cfg, store, client, srcs, policy, log)
			if err := prepareDestination(ctx, c, !noDeliver); err != nil {
				return err
			}

			fmt.Fprintf(a.stdout, "Backfilling %s from %s (mode: %s) for %s\n", src.ID(), src.Location(), policy.Mode(), c.Destination())
			res, err := c.Snapshot(ctx, src, force, force)
			if err != nil {
				return fmt.Errorf("backfill: %w", err)
			}
			fmt.Fprintf(a.stdout, "Queued %d records (%d unchanged) in %s\n", res.Enqueued, res.Skipped, res.Duration.Round(time.Millisecond))
			if noDeliver {
				fmt.Fprintln(a.stdout, "Delivery skipped (--no-deliver); `vario run` will deliver the spool.")
				return nil
			}
			fmt.Fprintf(a.stdout, "Delivering to %s (database %s)...\n", cfg.ClickHouse.URL, cfg.ClickHouse.Database)
			dr, err := c.Drain(ctx)
			fmt.Fprintf(a.stdout, "Delivered %d rows\n", dr.Delivered)
			if err != nil {
				return withCode(ExitIncomplete, fmt.Errorf("delivery incomplete, %d rows remain spooled: %w", dr.Remaining, err))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&source, "source", "", "source to backfill (t3code, claudecode or codex)")
	cmd.Flags().BoolVar(&force, "force", false, "re-send all records and the full event history even if unchanged")
	cmd.Flags().BoolVar(&noDeliver, "no-deliver", false, "only fill the local spool; do not contact ClickHouse")
	_ = cmd.MarkFlagRequired("source")
	return cmd
}
