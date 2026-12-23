package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/IbiliAze/storelet/client"
)

// files holds what the commands that use a server share.
type files struct {
	Deps
	url, keyFile string
	json         bool
}

func addFileCommands(root *cobra.Command, d Deps) {
	f := &files{Deps: d}
	for _, cmd := range []*cobra.Command{f.put(), f.upload(), f.get(), f.stat(), f.list(), f.remove(), f.link()} {
		cmd.GroupID = "files"
		cmd.Flags().StringVar(&f.url, "url", "", "storelet's address, over STORELET_URL")
		// There is no flag for the key itself: it would stay in the shell's
		// history and show in the list of processes.
		cmd.Flags().StringVar(&f.keyFile, "api-key-file", "", "a file that holds the API key, over STORELET_API_KEY")
		root.AddCommand(cmd)
	}
}

func (f *files) client() (*client.Client, error) {
	url, key := f.url, f.Getenv("STORELET_API_KEY")
	if url == "" {
		url = f.Getenv("STORELET_URL")
	}
	if url == "" {
		return nil, errors.New("set STORELET_URL to storelet's address, or pass --url")
	}
	if f.keyFile != "" {
		raw, err := os.ReadFile(f.keyFile)
		if err != nil {
			return nil, err
		}
		key = strings.TrimSpace(string(raw))
	}
	if key == "" {
		return nil, errors.New("set STORELET_API_KEY, or pass --api-key-file")
	}
	return client.New(url, key)
}

// target splits BUCKET/KEY. A target that ends in a slash, or is a bucket
// alone, takes name as the last part of its key.
func target(arg, name string) (bucket, key string, err error) {
	bucket, key, _ = strings.Cut(arg, "/")
	if key == "" || strings.HasSuffix(key, "/") {
		key += name
	}
	if bucket == "" || key == "" || strings.HasSuffix(key, "/") {
		return "", "", fmt.Errorf("%w, not %q", errTarget, arg)
	}
	return bucket, key, nil
}

func (f *files) jsonFlag(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().BoolVar(&f.json, "json", false, "print JSON")
	return cmd
}

func (f *files) print(w io.Writer, o client.Object) error {
	if f.json {
		return json.NewEncoder(w).Encode(o)
	}
	fmt.Fprintf(w, "%s/%s\n  type      %s\n  size      %s (%d)\n  modified  %s\n  etag      %s\n",
		o.Bucket, o.Key, o.ContentType, bytesText(o.Size), o.Size, o.ModifiedAt.Format(time.RFC3339), o.ETag)
	return nil
}

// source opens the file to send. "-" is standard input, of unknown size and
// with no name.
func source(cmd *cobra.Command, name string) (r io.ReadCloser, size int64, base string, err error) {
	if name == "-" {
		return io.NopCloser(cmd.InOrStdin()), -1, "", nil
	}
	file, err := os.Open(name) //nolint:gosec // the person at the keyboard names their own file
	if err != nil {
		return nil, 0, "", err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a file", name)
	}
	if err != nil {
		_ = file.Close()
		return nil, 0, "", err
	}
	return file, info.Size(), filepath.Base(name), nil
}

func (f *files) put() *cobra.Command {
	var o client.PutOptions
	cmd := f.jsonFlag(&cobra.Command{
		Use: "put FILE BUCKET/KEY", Short: "Store a file (FILE may be - for standard input)", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, size, name, err := source(cmd, args[0])
			if err != nil {
				return err
			}
			defer func() { _ = body.Close() }()
			bucket, key, err := target(args[1], name)
			if err != nil {
				return err
			}
			c, err := f.client()
			if err != nil {
				return err
			}
			o.Size = size
			stored, err := c.Put(cmd.Context(), bucket, key, body, o)
			if err != nil {
				return err
			}
			return f.print(cmd.OutOrStdout(), stored)
		},
	})
	cmd.Flags().StringVar(&o.ContentType, "type", "", "the media type (default: storelet works it out)")
	cmd.Flags().BoolVar(&o.OnlyIfNew, "only-if-new", false, "refuse to replace a file")
	return cmd
}

func (f *files) upload() *cobra.Command {
	var o client.UploadOptions
	cmd := f.jsonFlag(&cobra.Command{
		Use: "upload FILE BUCKET/KEY", Short: "Store a file by a signed upload, straight to the provider", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, size, name, err := source(cmd, args[0])
			if err != nil {
				return err
			}
			defer func() { _ = body.Close() }()
			bucket, key, err := target(args[1], name)
			if err != nil {
				return err
			}
			file, ok := body.(*os.File)
			if !ok {
				return errors.New("a signed upload needs a file whose size is known; use `storelet put` for standard input")
			}
			if o.ContentType == "" {
				if o.ContentType, err = sniff(file); err != nil {
					return err
				}
			}
			c, err := f.client()
			if err != nil {
				return err
			}
			o.Size = size
			stored, err := c.Upload(cmd.Context(), bucket, key, file, o)
			if err != nil {
				return err
			}
			return f.print(cmd.OutOrStdout(), stored)
		},
	})
	cmd.Flags().StringVar(&o.ContentType, "type", "", "the media type (default: from the file's first bytes)")
	cmd.Flags().BoolVar(&o.OnlyIfNew, "only-if-new", false, "refuse to replace a file")
	return cmd
}

// sniff reads a file's type from its first bytes, and leaves it at the start.
func sniff(file io.ReadSeeker) (string, error) {
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	_, err = file.Seek(0, io.SeekStart)
	return http.DetectContentType(head[:n]), err
}

func (f *files) get() *cobra.Command {
	return &cobra.Command{
		Use: "get BUCKET/KEY [FILE]", Short: "Fetch a file (FILE may be - for standard output)", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, key, err := target(args[0], "")
			if err != nil {
				return err
			}
			c, err := f.client()
			if err != nil {
				return err
			}
			file, err := c.Get(cmd.Context(), bucket, key)
			if err != nil {
				return err
			}
			defer func() { _ = file.Close() }()
			to := path.Base(key)
			if len(args) == 2 {
				to = args[1]
			}
			if to == "-" {
				_, err := io.Copy(cmd.OutOrStdout(), file)
				return err
			}
			return save(to, file)
		},
	}
}

// save writes beside the target and then renames, so that a download that
// breaks off never replaces a good file with half of one.
func save(to string, from io.Reader) error {
	tmp, err := os.CreateTemp(filepath.Dir(to), ".storelet-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(tmp, from)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), to)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

func (f *files) stat() *cobra.Command {
	return f.jsonFlag(&cobra.Command{
		Use: "stat BUCKET/KEY", Short: "Describe a file", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, key, err := target(args[0], "")
			if err != nil {
				return err
			}
			c, err := f.client()
			if err != nil {
				return err
			}
			o, err := c.Stat(cmd.Context(), bucket, key)
			if err != nil {
				return err
			}
			return f.print(cmd.OutOrStdout(), o)
		},
	})
}

func (f *files) list() *cobra.Command {
	return f.jsonFlag(&cobra.Command{
		Use: "ls BUCKET[/PREFIX]", Short: "List a bucket", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := f.client()
			if err != nil {
				return err
			}
			bucket, prefix, _ := strings.Cut(args[0], "/")
			for o, err := range c.List(cmd.Context(), bucket, client.ListOptions{Prefix: prefix}) {
				if err != nil {
					return err
				}
				if f.json {
					_ = json.NewEncoder(cmd.OutOrStdout()).Encode(o)
					continue
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s  %10s  %s\n", o.ModifiedAt.Format(time.RFC3339), bytesText(o.Size), o.Key)
			}
			return nil
		},
	})
}

func (f *files) remove() *cobra.Command {
	return &cobra.Command{
		Use: "rm BUCKET/KEY...", Short: "Delete files", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			type file struct{ bucket, key string }
			var all []file
			for _, arg := range args { // all of them are read before any is deleted
				bucket, key, err := target(arg, "")
				if err != nil {
					return err
				}
				all = append(all, file{bucket, key})
			}
			c, err := f.client()
			if err != nil {
				return err
			}
			for _, x := range all {
				if err := c.Delete(cmd.Context(), x.bucket, x.key); err != nil {
					return fmt.Errorf("%s/%s: %w", x.bucket, x.key, err)
				}
			}
			return nil
		},
	}
}

func (f *files) link() *cobra.Command {
	var expires time.Duration
	cmd := f.jsonFlag(&cobra.Command{
		Use: "link BUCKET/KEY", Short: "Make a link that anybody can open for a while", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, key, err := target(args[0], "")
			if err != nil {
				return err
			}
			c, err := f.client()
			if err != nil {
				return err
			}
			link, err := c.Link(cmd.Context(), bucket, key, expires)
			if err != nil {
				return err
			}
			if f.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(link)
			}
			fmt.Fprintln(cmd.OutOrStdout(), link.URL)
			if !link.ExpiresAt.IsZero() { // beside the point for a script reading the link
				fmt.Fprintln(cmd.ErrOrStderr(), "works until", link.ExpiresAt.Local().Format("2006-01-02 15:04 MST"))
			}
			return nil
		},
	})
	cmd.Flags().DurationVar(&expires, "expires", 0, "how long it works, up to 168h (default 15m)")
	return cmd
}
