package commands

import (
	"context"
	"fmt"
	"time"

	"github.com/kasuganosora/community/matrix/homeserver"
	"github.com/urfave/cli/v2"
)

func matrixFederationBackfillCommand() *cli.Command {
	return &cli.Command{
		Name:  "federation-backfill",
		Usage: "Fetch and store a dropped Matrix federation chain",
		Description: `Fetch one PDU and a bounded page of following timeline events from a remote
Matrix server, then persist them with the normal federation checks. Membership
changes only when a fetched membership event says so. This command never leaves,
kicks, or bans a local user on its own.

After a homeserver build that can persist large-room federation PDUs is deployed,
repair one room with:

  tootctl matrix federation-backfill --room ROOM_ID --event EVENT_ID --server ORIGIN --limit 50

ROOM_ID is the Matrix room id, EVENT_ID is the first dropped PDU, and ORIGIN is
the server to ask. Repeat the same command until incomplete=false and new inbound
messages are stored. Each run stores at most --limit events (1-200, default 50)
and makes at most five federation requests. It writes the local database and
does not restart the process. It does not backfill events that were never offered
by ORIGIN, and a resolved room state larger than the homeserver's state-set cap
still has to be repaired separately.`,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "room", Required: true, Usage: "Matrix room id to repair"},
			&cli.StringFlag{Name: "event", Required: true, Usage: "first dropped event id"},
			&cli.StringFlag{Name: "server", Required: true, Usage: "remote server name to query"},
			&cli.IntFlag{Name: "limit", Value: 50, Usage: "maximum events stored in this run (1-200)"},
		},
		Action: runMatrixFederationBackfill,
	}
}

func runMatrixFederationBackfill(c *cli.Context) error {
	hs, err := homeserver.OpenHomeServer()
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	if hs == nil {
		return cli.Exit("homeserver is not available", 1)
	}
	// Library paths read the process homeserver. Do not call InitHomeServer:
	// that also resumes partial joins.
	homeserver.GlobalHS = hs
	ctx, cancel := context.WithTimeout(c.Context, 2*time.Minute)
	defer cancel()
	result, err := homeserver.RepairFederationBackfill(ctx, hs, homeserver.FederationRepairRequest{
		RoomID:  c.String("room"),
		EventID: c.String("event"),
		Server:  c.String("server"),
		Limit:   c.Int("limit"),
	})
	for _, id := range result.Stored {
		fmt.Fprintf(c.App.Writer, "%s\n", id)
	}
	fmt.Fprintf(c.App.Writer, "stored=%d present=%d incomplete=%t\n", len(result.Stored), result.Present, result.Incomplete)
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}
	return nil
}
