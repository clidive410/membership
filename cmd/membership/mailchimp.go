package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/clidive410/membership/internal/config"
	"github.com/clidive410/membership/internal/mailchimp"
	"github.com/clidive410/membership/internal/members"
)

// mailchimpInterval is how often `serve` syncs the members to Mailchimp.
const mailchimpInterval = time.Hour

// newMailchimpSync returns nil when Mailchimp is not configured.
func newMailchimpSync(store *members.Store, getenv config.Getenv, log *slog.Logger) (*mailchimp.Syncer, error) {
	c, err := config.LoadMailchimp(getenv)
	if c == nil || err != nil {
		return nil, err
	}
	client, err := mailchimp.NewClient(c.APIKey, c.AudienceID)
	if err != nil {
		return nil, err
	}
	return &mailchimp.Syncer{Members: store, Client: client, Log: log, Now: func() time.Time { return time.Now().UTC() }}, nil
}

func mailchimpCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "sync" {
		return errors.New("usage: membership mailchimp sync [-dry-run]")
	}
	fs := flag.NewFlagSet("mailchimp sync", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "count what would change, without changing Mailchimp")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	log := cliLogger()
	mstore, _, closeDB, err := openAppDB(ctx, log)
	if err != nil {
		return err
	}
	defer closeDB()
	syncer, err := newMailchimpSync(mstore, os.Getenv, log)
	if err != nil {
		return err
	}
	if syncer == nil {
		return errors.New("MAILCHIMP_API_KEY (or _FILE) and MAILCHIMP_AUDIENCE_ID are required")
	}
	syncer.DryRun = *dryRun
	res, err := syncer.Run(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, res)
	if *dryRun {
		fmt.Fprintln(out, "dry run: Mailchimp was not changed")
	}
	return nil
}
