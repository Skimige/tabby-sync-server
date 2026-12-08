// Command tabbysync is a self-hosted config sync server for the Tabby terminal.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Skimige/tabby-sync-server/internal/api"
	"github.com/Skimige/tabby-sync-server/internal/store"
)

var version = "dev"

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return version
}

const usage = `tabbysync - self-hosted config sync server for Tabby

Usage:
  tabbysync serve   [flags]                  run the HTTP(S) server
  tabbysync user    add <name>               create a user and print its sync token
  tabbysync user    list                     list users
  tabbysync user    rotate <name>            replace a user's token and print the new one
  tabbysync user    delete <name>            delete a user and all their configs
  tabbysync config  list [<user>]            list configs (of one user, or all)
  tabbysync config  show <id> [<version>]    print the current or a historical config content
  tabbysync config  history <id>             list saved previous versions of a config
  tabbysync config  restore <id> <version>   make a historical version current again
  tabbysync version                          print the binary version

Every command accepts -db <path> (env TABBYSYNC_DB, default ./tabbysync.db).
Run "tabbysync serve -h" for server flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "user":
		err = userCmd(os.Args[2:])
	case "config":
		err = configCmd(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println(buildVersion())
		return
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, err := strconv.ParseBool(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func dbFlag(fs *flag.FlagSet) *string {
	return fs.String("db", env("TABBYSYNC_DB", "tabbysync.db"), "SQLite database path (env TABBYSYNC_DB)")
}

// ---- serve ----

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dbPath := dbFlag(fs)
	listen := fs.String("listen", env("TABBYSYNC_LISTEN", ":8080"), "listen address (env TABBYSYNC_LISTEN)")
	certFile := fs.String("tls-cert", env("TABBYSYNC_TLS_CERT", ""), "TLS certificate file; serves HTTPS when set together with -tls-key (env TABBYSYNC_TLS_CERT)")
	keyFile := fs.String("tls-key", env("TABBYSYNC_TLS_KEY", ""), "TLS private key file (env TABBYSYNC_TLS_KEY)")
	history := fs.Int("history", envInt("TABBYSYNC_HISTORY", 50), "previous versions kept per config, 0 disables (env TABBYSYNC_HISTORY)")
	maxBodyMB := fs.Int("max-body-mb", envInt("TABBYSYNC_MAX_BODY_MB", 32), "maximum request body size in MiB (env TABBYSYNC_MAX_BODY_MB)")
	validate := fs.Bool("validate-yaml", envBool("TABBYSYNC_VALIDATE_YAML", true), "reject uploads that are not a YAML mapping (env TABBYSYNC_VALIDATE_YAML)")
	trustProxy := fs.Bool("trust-proxy", envBool("TABBYSYNC_TRUST_PROXY", false), "trust forwarding headers from non-loopback proxies for request logging (env TABBYSYNC_TRUST_PROXY)")
	logJSON := fs.Bool("log-json", envBool("TABBYSYNC_LOG_JSON", false), "log in JSON format (env TABBYSYNC_LOG_JSON)")
	fs.Parse(args)

	var handler slog.Handler = slog.NewTextHandler(os.Stderr, nil)
	if *logJSON {
		handler = slog.NewJSONHandler(os.Stderr, nil)
	}
	log := slog.New(handler)

	if (*certFile == "") != (*keyFile == "") {
		return errors.New("-tls-cert and -tls-key must be set together")
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	st.HistoryLimit = *history

	srv := &http.Server{
		Addr: *listen,
		Handler: (&api.Server{
			Store: st, Log: log, MaxBodySize: int64(*maxBodyMB) << 20, ValidateYAML: *validate, TrustProxy: *trustProxy,
		}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	tlsOn := *certFile != ""
	if tlsOn {
		cr := &certReloader{certFile: *certFile, keyFile: *keyFile}
		if _, err := cr.get(nil); err != nil {
			return fmt.Errorf("load TLS certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cr.get}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "version", buildVersion(), "addr", *listen, "tls", tlsOn, "db", *dbPath, "history", *history)
		if !tlsOn {
			log.Warn("serving plain HTTP: Tabby only syncs over HTTPS, so put a TLS reverse proxy in front")
			errCh <- srv.ListenAndServe()
		} else {
			errCh <- srv.ListenAndServeTLS("", "")
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

// certReloader re-reads the certificate when the files change on disk (e.g. after a
// certbot/acme.sh renewal), checking at most once every 30 seconds.
type certReloader struct {
	certFile, keyFile string
	mu                sync.Mutex
	cert              *tls.Certificate
	modCert, modKey   time.Time
	checked           time.Time
}

func (c *certReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && time.Since(c.checked) < 30*time.Second {
		return c.cert, nil
	}
	c.checked = time.Now()
	ci, err1 := os.Stat(c.certFile)
	ki, err2 := os.Stat(c.keyFile)
	if err := errors.Join(err1, err2); err != nil {
		if c.cert != nil {
			return c.cert, nil // keep serving the last good certificate
		}
		return nil, err
	}
	if c.cert != nil && ci.ModTime().Equal(c.modCert) && ki.ModTime().Equal(c.modKey) {
		return c.cert, nil
	}
	cert, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		if c.cert != nil {
			return c.cert, nil
		}
		return nil, err
	}
	c.cert, c.modCert, c.modKey = &cert, ci.ModTime(), ki.ModTime()
	return c.cert, nil
}

// ---- admin CLI ----

func openStore(fs *flag.FlagSet, args []string) (*store.Store, []string, error) {
	dbPath := dbFlag(fs)
	rest := parseInterspersed(fs, args)
	st, err := store.Open(*dbPath)
	return st, rest, err
}

// parseInterspersed lets flags appear before or after positional arguments
// (the standard flag package stops at the first positional one).
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var positional []string
	for {
		fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			return positional
		}
		if args[0] == "--" {
			return append(positional, args[1:]...)
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func need(args []string, n int, what string) error {
	if len(args) < n {
		return fmt.Errorf("missing argument: %s", what)
	}
	return nil
}

func userCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tabbysync user add|list|rotate|delete")
	}
	sub := args[0]
	st, rest, err := openStore(flag.NewFlagSet("user "+sub, flag.ExitOnError), args[1:])
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	switch sub {
	case "add":
		if err := need(rest, 1, "<name>"); err != nil {
			return err
		}
		u, token, err := st.CreateUser(ctx, rest[0])
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("user %q already exists", rest[0])
		}
		if err != nil {
			return err
		}
		fmt.Printf("created user %q (id %d)\nsync token (shown only once): %s\n", u.Username, u.ID, token)
	case "rotate":
		if err := need(rest, 1, "<name>"); err != nil {
			return err
		}
		token, err := st.RotateToken(ctx, rest[0])
		if err != nil {
			return notFound(err, "user", rest[0])
		}
		fmt.Printf("new sync token for %q (shown only once): %s\n", rest[0], token)
	case "delete":
		if err := need(rest, 1, "<name>"); err != nil {
			return err
		}
		if err := st.DeleteUser(ctx, rest[0]); err != nil {
			return notFound(err, "user", rest[0])
		}
		fmt.Printf("deleted user %q and all their configs\n", rest[0])
	case "list":
		us, err := st.ListUsers(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tUSERNAME\tCREATED")
		for _, u := range us {
			fmt.Fprintf(tw, "%d\t%s\t%s\n", u.ID, u.Username, u.CreatedAt.Local().Format(time.DateTime))
		}
		tw.Flush()
	default:
		return fmt.Errorf("unknown user command %q", sub)
	}
	return nil
}

func configCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: tabbysync config list|show|history|restore")
	}
	sub := args[0]
	st, rest, err := openStore(flag.NewFlagSet("config "+sub, flag.ExitOnError), args[1:])
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	switch sub {
	case "list":
		var uid int64
		names := map[int64]string{}
		us, err := st.ListUsers(ctx)
		if err != nil {
			return err
		}
		for _, u := range us {
			names[u.ID] = u.Username
			if len(rest) > 0 && u.Username == rest[0] {
				uid = u.ID
			}
		}
		if len(rest) > 0 && uid == 0 {
			return fmt.Errorf("user %q not found", rest[0])
		}
		cs, err := st.ListConfigs(ctx, uid)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tUSER\tNAME\tSIZE\tTABBY VERSION\tMODIFIED")
		for _, c := range cs {
			v := "-"
			if c.LastUsedWithVersion != nil {
				v = *c.LastUsedWithVersion
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%s\t%s\n", c.ID, names[c.UserID], c.Name, len(c.Content), v,
				c.ModifiedAt.Local().Format(time.DateTime))
		}
		tw.Flush()
	case "show":
		if err := need(rest, 1, "<id>"); err != nil {
			return err
		}
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid config id %q", rest[0])
		}
		if len(rest) > 1 {
			vid, err := strconv.ParseInt(rest[1], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid version id %q", rest[1])
			}
			v, err := st.GetVersion(ctx, id, vid)
			if err != nil {
				return notFound(err, "version", rest[1])
			}
			fmt.Print(v.Content)
			return nil
		}
		c, err := st.GetConfig(ctx, 0, id)
		if err != nil {
			return notFound(err, "config", rest[0])
		}
		fmt.Print(c.Content)
	case "history":
		if err := need(rest, 1, "<id>"); err != nil {
			return err
		}
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid config id %q", rest[0])
		}
		if _, err := st.GetConfig(ctx, 0, id); err != nil {
			return notFound(err, "config", rest[0])
		}
		vs, err := st.ListVersions(ctx, id)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "VERSION\tSIZE\tTABBY VERSION\tCURRENT SINCE")
		for _, v := range vs {
			tv := "-"
			if v.LastUsedWithVersion != nil {
				tv = *v.LastUsedWithVersion
			}
			fmt.Fprintf(tw, "%d\t%d\t%s\t%s\n", v.ID, len(v.Content), tv, v.CreatedAt.Local().Format(time.DateTime))
		}
		tw.Flush()
	case "restore":
		if err := need(rest, 2, "<id> <version>"); err != nil {
			return err
		}
		id, err1 := strconv.ParseInt(rest[0], 10, 64)
		vid, err2 := strconv.ParseInt(rest[1], 10, 64)
		if err1 != nil || err2 != nil {
			return errors.New("config id and version must be integers")
		}
		c, err := st.RestoreVersion(ctx, id, vid)
		if err != nil {
			return notFound(err, "config/version", rest[0]+"/"+rest[1])
		}
		fmt.Printf("restored config %d to version %d; devices with auto sync will download it within a minute\n", c.ID, vid)
	default:
		return fmt.Errorf("unknown config command %q", sub)
	}
	return nil
}

func notFound(err error, kind, name string) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%s %q not found", kind, name)
	}
	return err
}
