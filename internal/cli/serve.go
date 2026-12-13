package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/dimetron/web-term/internal/ptyshell"
	"github.com/dimetron/web-term/internal/server"
	"github.com/dimetron/web-term/internal/session"
	"github.com/dimetron/web-term/internal/webui"
)

// tokenEnv supplies the access token without exposing it in the process list.
const tokenEnv = "WEBTERM_TOKEN" //nolint:gosec // the name of a variable, not a credential

type serveOptions struct {
	addr        string
	dir         string
	allowRemote bool
	open        bool
	sessionTTL  time.Duration
	maxSessions int
	replayBytes int
	tlsCert     string
	tlsKey      string
}

func newServeCmd(root *rootOptions) *cobra.Command {
	opts := &serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve [flags] [-- command [args...]]",
		Short: "Start the web terminal server",
		Long: `Start an HTTP server that attaches browsers to a terminal.

Each browser tab gets its own session running the given command, or your
login shell ($SHELL) when none is given. A session outlives its connection:
reloading the page, or losing the network, reattaches to the same shell and
replays what was missed.

The server prints a URL containing an access token. Anyone who
has that URL can run commands as you, so by default it only listens on
loopback; binding any other address requires --allow-remote.`,
		Example: `  webterm serve
  webterm serve --addr 127.0.0.1:9000 --open
  webterm serve --dir ~/src/project -- tmux new -A -s main
  webterm serve --addr 0.0.0.0:7681 --allow-remote --tls-cert cert.pem --tls-key key.pem`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return opts.run(cmd, root, args)
		},
	}

	flags := cmd.Flags()
	flags.StringVarP(&opts.addr, "addr", "a", "127.0.0.1:7681", "address to listen on (port 0 picks a free port)")
	flags.StringVarP(&opts.dir, "dir", "C", "", "working directory for new sessions (default: current directory)")
	flags.BoolVar(&opts.allowRemote, "allow-remote", false, "permit listening on a non-loopback address")
	flags.BoolVar(&opts.open, "open", false, "open the terminal in the default browser")
	flags.DurationVar(&opts.sessionTTL, "session-ttl", 10*time.Minute, "how long a session survives with no browser attached (0 ends it on disconnect)")
	flags.IntVar(&opts.maxSessions, "max-sessions", session.DefaultMaxSessions, "maximum concurrent sessions")
	flags.IntVar(&opts.replayBytes, "replay-bytes", session.DefaultReplayBytes, "output kept per session for replay on reattach")
	flags.StringVar(&opts.tlsCert, "tls-cert", "", "TLS certificate file (enables HTTPS together with --tls-key)")
	flags.StringVar(&opts.tlsKey, "tls-key", "", "TLS private key file")
	return cmd
}

func (o *serveOptions) validate() error {
	switch {
	case !server.IsLoopback(o.addr) && !o.allowRemote:
		return fmt.Errorf("refusing to listen on %s: that exposes a shell to the network; "+
			"use a loopback address or pass --allow-remote", o.addr)
	case (o.tlsCert == "") != (o.tlsKey == ""):
		return errors.New("--tls-cert and --tls-key must be given together")
	case o.sessionTTL < 0:
		return errors.New("--session-ttl must not be negative")
	case o.maxSessions < 1:
		return errors.New("--max-sessions must be at least 1")
	case o.replayBytes < 1:
		return errors.New("--replay-bytes must be at least 1")
	}
	if o.dir != "" {
		if info, err := os.Stat(o.dir); err != nil {
			return fmt.Errorf("--dir: %w", err)
		} else if !info.IsDir() {
			return fmt.Errorf("--dir: %s is not a directory", o.dir)
		}
	}
	return nil
}

func (o *serveOptions) run(cmd *cobra.Command, root *rootOptions, args []string) error {
	if err := o.validate(); err != nil {
		return err
	}
	logger, err := root.logger(cmd.ErrOrStderr())
	if err != nil {
		return err
	}

	command := args
	if len(command) == 0 {
		command = ptyshell.DefaultCommand()
	}
	if _, err := exec.LookPath(command[0]); err != nil {
		return fmt.Errorf("command not found: %w", err)
	}

	token := os.Getenv(tokenEnv)
	if token == "" {
		if token, err = server.NewToken(); err != nil {
			return err
		}
	}

	sessions := session.NewRegistry(func() (session.Shell, error) {
		return ptyshell.Start(ptyshell.Options{Command: command, Dir: o.dir})
	}, session.Options{
		MaxSessions: o.maxSessions,
		ReplayBytes: o.replayBytes,
		IdleTTL:     o.sessionTTL,
	})

	srv, err := server.New(server.Config{
		Addr:     o.addr,
		Token:    token,
		Sessions: sessions,
		Static:   webui.FS(),
		TLSCert:  o.tlsCert,
		TLSKey:   o.tlsKey,
		Logger:   logger,
	})
	if err != nil {
		sessions.Close()
		return err
	}

	ctx := cmd.Context()
	ln, err := srv.Listen(ctx)
	if err != nil {
		sessions.Close()
		return err
	}

	url := srv.URL(ln)
	logger.Info("serving terminal", "addr", ln.Addr().String(), "command", command)
	if !server.IsLoopback(o.addr) {
		logger.Warn("listening on a non-loopback address: the access token is the only protection",
			"tls", o.tlsCert != "")
	}
	// The URL goes to stdout, alone, so scripts can capture it.
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), url)

	if o.open {
		if err := openBrowser(ctx, url); err != nil {
			logger.Warn("could not open a browser", "err", err)
		}
	}
	return srv.Serve(ctx, ln)
}

// openBrowser asks the desktop to open url.
func openBrowser(ctx context.Context, url string) error {
	var name string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	default:
		name = "xdg-open"
	}
	return exec.CommandContext(ctx, name, url).Start() //nolint:gosec // fixed program; the URL is our own
}
