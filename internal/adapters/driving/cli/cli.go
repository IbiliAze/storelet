// Package cli is storelet's command line. The commands that run or look after
// a server go through an Operator; the ones that handle files are an ordinary
// caller of the HTTP API.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/IbiliAze/storelet/internal/app"
)

// Source says where the config comes from.
type Source struct {
	Path  string
	Flags map[string]string // settings given as flags
}

// Operator does what needs the config and every credential in it.
type Operator interface {
	Serve(ctx context.Context, s Source) error
	// Check reads the config and describes it. With connect it tries every
	// backend too, and says which of them work even if others do not.
	Check(ctx context.Context, s Source, connect bool) (string, error)
	// Sweep deletes abandoned uploads. An age of 0 is the config's sweep_after.
	Sweep(ctx context.Context, s Source, olderThan time.Duration) (int, error)
	Copy(ctx context.Context, s Source, in app.CopyInput) (app.CopyReport, error)
}

// Deps is what the commands need.
type Deps struct {
	Operator Operator
	Version  string
	Getenv   func(string) string
}

// New builds the command tree.
func New(d Deps) *cobra.Command {
	root := &cobra.Command{
		Use:   "storelet",
		Short: "One address for every app's files, whichever provider holds them",
		// A failure that is not about the command line needs no lesson on it.
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       d.Version,
	}
	root.AddGroup(&cobra.Group{ID: "server", Title: "Running a server:"}, &cobra.Group{ID: "files", Title: "Using one (needs STORELET_URL and STORELET_API_KEY):"})

	path := d.Getenv("STORELET_CONFIG")
	if path == "" {
		path = "storelet.yaml"
	}
	for _, build := range []func(Deps, *string) *cobra.Command{serve, configCheck, sweep, copyBucket} {
		cmd := build(d, &path)
		cmd.GroupID = "server"
		cmd.PersistentFlags().StringVarP(&path, "config", "c", path, "the config file, or set STORELET_CONFIG")
		root.AddCommand(cmd)
	}
	keys := &cobra.Command{Use: "keys", Short: "Make API keys", GroupID: "server"}
	keys.AddCommand(newKey())
	root.AddCommand(keys)
	addFileCommands(root, d)
	root.AddCommand(&cobra.Command{
		Use: "version", Short: "Print the version", Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) { fmt.Fprintln(cmd.OutOrStdout(), "storelet", d.Version) },
	})
	return root
}

func serve(d Deps, path *string) *cobra.Command {
	var listen string
	cmd := &cobra.Command{
		Use: "serve", Short: "Run the server", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s := Source{Path: *path, Flags: map[string]string{}}
			if cmd.Flags().Changed("listen") {
				s.Flags["listen"] = listen
			}
			return d.Operator.Serve(cmd.Context(), s)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "the address to serve on, over the config's")
	return cmd
}

func configCheck(d Deps, path *string) *cobra.Command {
	var connect bool
	check := &cobra.Command{
		Use: "check", Short: "Check the config without starting the server", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := d.Operator.Check(cmd.Context(), Source{Path: *path}, connect)
			if report != "" {
				fmt.Fprintln(cmd.OutOrStdout(), report)
			}
			return err
		},
	}
	check.Flags().BoolVar(&connect, "connect", false, "store, read, list and delete a small file on every backend as well")
	parent := &cobra.Command{Use: "config", Short: "Check the config"}
	parent.AddCommand(check)
	return parent
}

func sweep(d Deps, path *string) *cobra.Command {
	var age time.Duration
	cmd := &cobra.Command{
		Use: "sweep", Short: "Delete signed uploads that were never completed", Args: cobra.NoArgs,
		Long: "Delete signed uploads that were never completed. A running server does this by itself.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			n, err := d.Operator.Sweep(cmd.Context(), Source{Path: *path}, age)
			if err == nil || n > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%d deleted\n", n)
			}
			return err
		},
	}
	cmd.Flags().DurationVar(&age, "older-than", 0, "how old they must be (default: the config's sweep_after)")
	return cmd
}

func copyBucket(d Deps, path *string) *cobra.Command {
	var to string
	var verbose bool
	cmd := &cobra.Command{
		Use: "copy BUCKET --to BACKEND", Short: "Copy a bucket's files to another backend", Args: cobra.ExactArgs(1),
		Long: "Copy a bucket's files to another backend, reading each copy back to check it. The source is\n" +
			"never changed. Run it again and it copies only what is new, so stopping it does no harm.",
		RunE: func(cmd *cobra.Command, args []string) error {
			report, err := d.Operator.Copy(cmd.Context(), Source{Path: *path}, app.CopyInput{
				Bucket: args[0], To: to,
				Progress: func(file string, outcome app.CopyOutcome) {
					if verbose || outcome == app.Unreadable || outcome == app.TooLong {
						fmt.Fprintf(cmd.ErrOrStderr(), "%-10s  %s\n", outcome, file)
					}
				},
			})
			if err != nil && report == (app.CopyReport{}) {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%d copied (%s), %d already there\n", report.Copied, bytesText(report.Bytes), report.Unchanged)
			if report.Skipped > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%d skipped: storelet could not serve files with such names\n", report.Skipped)
			}
			if report.Gone > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%d deleted from %s meanwhile, and left out\n", report.Gone, args[0])
			}
			if report.Unreadable > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%d could not be read: copy again, and store again or delete those that fail twice\n", report.Unreadable)
			}
			if report.TooLong > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%d left out: their names are longer than %s takes\n", report.TooLong, to)
			}
			if report.Extra > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%d on %s that %s does not have, and will have once it is switched there: -v names them\n", report.Extra, to, args[0])
			}
			return err
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "the backend to copy to")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "name every file")
	_ = cmd.MarkFlagRequired("to") // fails only for a flag that does not exist
	return cmd
}

func newKey() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "new", Short: "Make an API key and the hash that goes in the config", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			key, hash := app.NewAPIKey()
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"key": key, "hash": hash})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "key   %s\nhash  %s\n\nGive the key to the client: it is not kept and cannot be shown again.\n"+
				"Put the hash under the client's key_hashes in the config, and restart storelet.\n", key, hash)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func bytesText(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	value, unit := float64(n)/1024, 0
	for value >= 1024 {
		value, unit = value/1024, unit+1
	}
	return fmt.Sprintf("%.1f %ciB", value, "KMGTPE"[unit])
}

var errTarget = errors.New("name one file as BUCKET/KEY")
