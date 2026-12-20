package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

const projectDeleteUsage = "usage: readyci project delete [--api-url URL] [--token TOKEN] --project PROJECT --confirm PROJECT [--reason TEXT] [--json]"

func projectDeleteCommand(args []string) error {
	fs := flag.NewFlagSet("project delete", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	apiURL, apiToken := apiFlags(fs)
	// Unlike other project commands, the project has no default: a deletion
	// must not follow whichever checkout or environment the shell is in.
	projectID := fs.String("project", "", "project id to delete (required; never read from .readyci.yml or READYCI_PROJECT_ID)")
	confirm := fs.String("confirm", "", "the same project id again, to confirm the deletion (required)")
	reason := fs.String("reason", "", "reason to record in the audit log")
	jsonOutput := fs.Bool("json", false, "print machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return cliConfigError(err.Error(), err)
	}
	if fs.NArg() != 0 {
		return cliConfigError(projectDeleteUsage, nil)
	}
	if err := validateControlFreeValue("project_id", *projectID); err != nil {
		return err
	}
	project := strings.TrimSpace(*projectID)
	if project == "" {
		return cliConfigError("--project is required: readyci project delete never takes the project from .readyci.yml or READYCI_PROJECT_ID", nil)
	}
	if *confirm != project {
		return cliConfigError(fmt.Sprintf("deleting project %s is permanent and its ID cannot be reused; to proceed, also pass --confirm %s", project, shellQuoteArg(project)), nil)
	}
	client, err := authenticatedClient(*apiURL, *apiToken)
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	resp, err := client.DeleteProject(ctx, project, strings.TrimSpace(*reason))
	if err != nil {
		return err
	}
	if *jsonOutput {
		return writeJSONOutput(resp)
	}
	if !resp.Deleted {
		fmt.Printf("project %s was already deleted at %s\n", resp.ProjectID, resp.DeletedAt.Format(time.RFC3339))
		return nil
	}
	fmt.Printf("deleted project %s\n", resp.ProjectID)
	fmt.Printf("deleted_at: %s\n", resp.DeletedAt.Format(time.RFC3339))
	fmt.Printf("deleted_secrets: %d\n", resp.DeletedSecrets)
	fmt.Printf("purged_cache_lanes: %d\n", resp.PurgedCacheLanes)
	return nil
}
