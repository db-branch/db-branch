package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"runtime"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/db-branch/db-branch/internal/domain"
)

// TunnelDialOptions configures an HTTPS WebSocket tunnel listener on 127.0.0.1.
type TunnelDialOptions struct {
	Remote      RemoteOptions
	WSPath      string
	Ticket      string
	LocalListen string
	PostgresTLS bool
}

// TunnelSession manages one active client-side multiplexed tunnel listener.
type TunnelSession interface {
	Addr() string
	Serve(ctx context.Context) error
	Close() error
}

type createTunnelResponse struct {
	TunnelID string `json:"tunnel_id"`
	Ticket   string `json:"ticket"`
	WSPath   string `json:"ws_path"`
	Engine   string `json:"engine"`
	Database string `json:"database"`
	User     string `json:"user"`
	Password string `json:"password"`
}

func (a *App) tunnelCommand() *cobra.Command {
	var localPort int
	var execCmd string
	var wakeTimeout time.Duration

	cmd := &cobra.Command{
		Use:   "tunnel <branch>",
		Short: "Forward a branch database port over HTTPS to 127.0.0.1",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runTunnel(cmd.Context(), args[0], localPort, execCmd, wakeTimeout)
		},
	}
	cmd.Flags().IntVar(&localPort, "local-port", 0, "local 127.0.0.1 TCP port to listen on (0 picks an ephemeral port)")
	cmd.Flags().StringVar(&execCmd, "exec", "", "run a command with DB connection env vars and close the tunnel when it exits")
	cmd.Flags().DurationVar(&wakeTimeout, "wake-timeout", 120*time.Second, "max time to wait when waking a paused branch")
	return cmd
}

func (a *App) runTunnel(ctx context.Context, branch string, localPort int, execCmd string, wakeTimeout time.Duration) error {
	n, err := domain.ParseName(branch)
	if err != nil {
		return err
	}
	if localPort < 0 || localPort > 65535 {
		return fmt.Errorf("invalid --local-port %d: must be 0..65535", localPort)
	}
	if wakeTimeout <= 0 {
		return fmt.Errorf("invalid --wake-timeout %s: must be positive", wakeTimeout)
	}
	if a.DialTunnel == nil {
		return errors.New("HTTPS tunnel transport is not configured")
	}

	opts, err := a.resolveRemoteOptions()
	if err != nil {
		return err
	}
	c, err := a.buildRemoteClient(opts)
	if err != nil {
		return err
	}

	res, err := a.createTunnelWithWake(ctx, c, n, wakeTimeout)
	if err != nil {
		return err
	}

	sess, err := a.DialTunnel(ctx, TunnelDialOptions{
		Remote:      opts,
		WSPath:      res.WSPath,
		Ticket:      res.Ticket,
		LocalListen: fmt.Sprintf("127.0.0.1:%d", localPort),
		PostgresTLS: res.Engine == "postgres",
	})
	if err != nil {
		return fmt.Errorf("connect tunnel: %w", err)
	}
	defer sess.Close()

	host, portStr, err := net.SplitHostPort(sess.Addr())
	if err != nil {
		return fmt.Errorf("parse local tunnel address %q: %w", sess.Addr(), err)
	}
	portNum, _ := strconv.Atoi(portStr)

	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- sess.Serve(serveCtx)
	}()

	if execCmd != "" {
		return a.runTunnelExec(execCmd, res, host, portStr, serveCancel, sess, serveErrCh)
	}

	if err := a.printTunnelInfo(n.String(), res, host, portNum); err != nil {
		serveCancel()
		_ = sess.Close()
		<-serveErrCh
		return err
	}

	select {
	case <-ctx.Done():
		serveCancel()
		_ = sess.Close()
		<-serveErrCh
		return nil
	case serr := <-serveErrCh:
		return serr
	}
}

func (a *App) createTunnelWithWake(ctx context.Context, c Client, n domain.Name, wakeTimeout time.Duration) (createTunnelResponse, error) {
	var res createTunnelResponse
	basePath := "/v1/branches/" + n.String() + "/tunnels"
	wakePath := basePath + "?wake=true&wake_timeout=" + url.QueryEscape(wakeTimeout.String())

	var br branchView
	if err := c.Do(ctx, "GET", "/v1/branches/"+n.String(), nil, &br); err == nil && isWakingStatus(br.Status) {
		fmt.Fprintf(a.Stderr, "Starting branch %s...\n", n)
		err := c.Do(ctx, "POST", wakePath, nil, &res)
		return res, err
	}
	err := c.Do(ctx, "POST", basePath, nil, &res)
	if err == nil {
		return res, nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == "conflict" {
		if gerr := c.Do(ctx, "GET", "/v1/branches/"+n.String(), nil, &br); gerr == nil && !isWakingStatus(br.Status) {
			return res, err
		}
		fmt.Fprintf(a.Stderr, "Starting branch %s...\n", n)
		if werr := c.Do(ctx, "POST", wakePath, nil, &res); werr == nil {
			return res, nil
		} else {
			return res, werr
		}
	}
	return res, err
}

func isWakingStatus(status string) bool {
	return status == string(domain.BranchPaused) || status == string(domain.BranchPausing) || status == string(domain.BranchResuming)
}

func (a *App) runTunnelExec(execCmd string, res createTunnelResponse, host, portStr string, cancel context.CancelFunc, sess TunnelSession, serveErrCh <-chan error) error {
	runner := a.ExecCommand
	if runner == nil {
		runner = runInteractiveCommand
	}
	shell, shellArgs := shellCommandForOS(runtime.GOOS, execCmd)
	code, runErr := runner(shell, shellArgs, tunnelExecEnv(res, host, portStr), a.Stdin, a.Stdout, a.Stderr)
	cancel()
	_ = sess.Close()
	<-serveErrCh
	if runErr != nil {
		return runErr
	}
	if code != 0 {
		return &ExitError{Code: code, Err: fmt.Errorf("command exited with code %d", code)}
	}
	return nil
}

func shellCommandForOS(goos, execCmd string) (string, []string) {
	if goos == "windows" {
		return "cmd", []string{"/C", execCmd}
	}
	return "sh", []string{"-c", execCmd}
}

func buildTunnelURL(res createTunnelResponse, host, portStr string) string {
	addr := net.JoinHostPort(host, portStr)
	u := &url.URL{
		Scheme: res.Engine,
		User:   url.UserPassword(res.User, res.Password),
		Host:   addr,
		Path:   "/",
	}
	if res.Engine == "postgres" {
		dbName := res.Database
		if dbName == "" {
			dbName = "postgres"
		}
		u.Path = "/" + dbName
		u.RawQuery = "sslmode=disable"
	} else if res.Database != "" {
		u.Path = "/" + res.Database
	}
	if res.Engine == "" {
		u.Scheme = "tcp"
	}
	return u.String()
}

func tunnelExecEnv(res createTunnelResponse, host, portStr string) []string {
	env := []string{
		"DB_HOST=" + host,
		"DB_PORT=" + portStr,
		"DB_USER=" + res.User,
		"DB_PASSWORD=" + res.Password,
		"DB_NAME=" + res.Database,
		"DB_ENGINE=" + res.Engine,
		"DB_URL=" + buildTunnelURL(res, host, portStr),
	}
	switch res.Engine {
	case "postgres":
		env = append(env,
			"PGHOST="+host,
			"PGPORT="+portStr,
			"PGUSER="+res.User,
			"PGPASSWORD="+res.Password,
			"PGDATABASE="+res.Database,
		)
	case "mysql", "mariadb":
		env = append(env,
			"MYSQL_HOST="+host,
			"MYSQL_TCP_PORT="+portStr,
			"MYSQL_USER="+res.User,
			"MYSQL_PWD="+res.Password,
		)
	}
	return env
}

func (a *App) printTunnelInfo(branch string, res createTunnelResponse, host string, port int) error {
	portStr := strconv.Itoa(port)
	dbURL := buildTunnelURL(res, host, portStr)
	if a.output == "json" {
		b, err := json.Marshal(map[string]any{
			"branch":    branch,
			"tunnel_id": res.TunnelID,
			"host":      host,
			"port":      port,
			"engine":    res.Engine,
			"database":  res.Database,
			"user":      res.User,
			"password":  res.Password,
			"url":       dbURL,
		})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(a.Stdout, "%s\n", b)
		return err
	}
	fmt.Fprintf(a.Stdout, "Tunnel %s ready for branch %q -> %s:%d (engine: %s)\n", res.TunnelID, branch, host, port, res.Engine)
	fmt.Fprintf(a.Stdout, "  User:     %s\n", res.User)
	fmt.Fprintf(a.Stdout, "  Password: %s\n", res.Password)
	fmt.Fprintf(a.Stdout, "  URL:      %s\n", dbURL)
	fmt.Fprintln(a.Stdout, "Press Ctrl+C to close the tunnel.")
	return nil
}
