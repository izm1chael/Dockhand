package main

import (
	"context"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/dockhand/dockhand/internal/daemon"
)

// shortContainerID trims a container ID to Docker's usual 12 characters.
func shortContainerID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// printRollbackPoints writes the retained rollback points as a table.
func printRollbackPoints(w io.Writer) error {
	points, err := daemon.ListRollbackPoints()
	if err != nil {
		return err
	}
	if len(points) == 0 {
		_, err := fmt.Fprintln(w, "no retained rollback points")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "CONTAINER\tNAME\tIMAGE\tRETAINED SINCE")
	for _, p := range points {
		since := ""
		if !p.Timestamp.IsZero() {
			since = p.Timestamp.Local().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", shortContainerID(p.ContainerID), p.ContainerName, p.OldImageID, since)
	}
	return tw.Flush()
}

// runRollback restores one retained rollback point.
func runRollback(ctx context.Context, hosts []daemon.Host, target string) error {
	rec, err := daemon.Rollback(ctx, hosts, target)
	if err != nil {
		return err
	}
	fmt.Printf("restored %s (%s) running image %s\n", rec.ContainerName, rec.ContainerID, rec.OldImageID)
	return nil
}
