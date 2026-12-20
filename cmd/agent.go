package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/smitt14ua/zeus/internal/agent"
	"github.com/smitt14ua/zeus/internal/protocol"
)

var agentCmd = &cobra.Command{
	Use:   "agent",
	Short: "Run zeus as a remote-controlled agent connected to a web panel",
	Long: `Run zeus as a remote-controlled agent connected to a web panel.

The token can be given with --token, read from a file with --token-file, or
taken from the ZEUS_TOKEN environment variable (in that order of precedence).
Prefer --token-file or ZEUS_TOKEN: a --token value is visible to other users
in the process list.

With --supervised (or ZEUS_SUPERVISED=1), a successful self-update makes the
agent exit with code 75 instead of starting a new copy of itself, so that a
supervisor (systemd, a scheduled task, a service wrapper) restarts it.`,
	Example: "  zeus agent --url wss://panel.example.com/ws/agent --token-file /etc/zeus/token\n" +
		"  ZEUS_TOKEN=abc123 zeus agent --url wss://panel.example.com/ws/agent --name server-A\n" +
		"  zeus agent --url wss://panel.example.com/ws/agent --token abc123",
	Args: cobra.NoArgs,
	Run:  runAgent,
}

func runAgent(cmd *cobra.Command, args []string) {
	url, _ := cmd.Flags().GetString("url")
	tokenFlag, _ := cmd.Flags().GetString("token")
	tokenFile, _ := cmd.Flags().GetString("token-file")
	supervised, _ := cmd.Flags().GetBool("supervised")
	name, _ := cmd.Flags().GetString("name")
	heartbeat, _ := cmd.Flags().GetDuration("heartbeat")
	reconnect, _ := cmd.Flags().GetDuration("reconnect")
	reconnectMax, _ := cmd.Flags().GetDuration("reconnect-max")
	allowRaw, _ := cmd.Flags().GetString("allow")

	if url == "" {
		fatalf("--url is required")
	}
	token, err := resolveAgentToken(tokenFlag, tokenFile, os.Getenv)
	if err != nil {
		fatal(err)
	}
	if !cmd.Flags().Changed("supervised") {
		supervised = envTrue(os.Getenv("ZEUS_SUPERVISED"))
	}
	if name == "" {
		h, err := os.Hostname()
		if err != nil {
			fatalf("resolving hostname: %v", err)
		}
		name = h
	}

	var allowedScopes []string
	if allowRaw != "" {
		for _, s := range strings.Split(allowRaw, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				allowedScopes = append(allowedScopes, s)
			}
		}
	}

	exec := buildExecutor()
	exec.SetAllowed(protocol.ResolveScopes(allowedScopes))

	client := &agent.Client{
		URL:               url,
		Token:             token,
		Name:              name,
		Version:           version,
		HeartbeatInterval: heartbeat,
		ReconnectDelay:    reconnect,
		MaxReconnectDelay: reconnectMax,
		Supervised:        supervised,
		Executor:          exec,
		AllowedScopes:     allowedScopes,
	}

	if err := client.Run(cmd.Context()); err != nil && err != context.Canceled {
		fatal(err)
	}
}

// resolveAgentToken picks the panel token: --token, else the contents of
// --token-file (surrounding whitespace trimmed), else $ZEUS_TOKEN.
func resolveAgentToken(flagToken, tokenFile string, getenv func(string) string) (string, error) {
	if flagToken != "" && tokenFile != "" {
		return "", fmt.Errorf("--token and --token-file are mutually exclusive")
	}
	if flagToken != "" {
		return flagToken, nil
	}
	if tokenFile != "" {
		data, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("reading --token-file: %w", err)
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("--token-file %s is empty", tokenFile)
		}
		return token, nil
	}
	if token := strings.TrimSpace(getenv("ZEUS_TOKEN")); token != "" {
		return token, nil
	}
	return "", fmt.Errorf("a token is required: set --token-file, ZEUS_TOKEN or --token")
}

// envTrue reports whether an environment value means "on" (1, true, yes, on).
func envTrue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// buildExecutor registers all supported remote commands.
func buildExecutor() *agent.Executor {
	exec := agent.NewExecutor()

	exec.Register(protocol.CmdProfileNew, func(ctx context.Context, args map[string]any, w io.Writer) error {
		format := agent.StringArg(args, "format")
		if format == "" {
			format = "json"
		}
		return execProfileNew(agent.StringArg(args, "name"), format, w)
	})

	exec.Register(protocol.CmdProfileAdd, func(ctx context.Context, args map[string]any, w io.Writer) error {
		content := agent.StringArg(args, "content")
		format := agent.StringArg(args, "format")
		if format == "" {
			format = "json"
		}
		return execProfileAdd(ctx, strings.NewReader(content), format,
			agent.StringArg(args, "name"), agent.BoolArg(args, "copy_keys"), true, w)
	})

	exec.Register(protocol.CmdProfileList, func(ctx context.Context, args map[string]any, w io.Writer) error {
		return execProfileList(ctx, "json", w)
	})

	exec.Register(protocol.CmdProfileInfo, func(ctx context.Context, args map[string]any, w io.Writer) error {
		format := agent.StringArg(args, "format")
		if format == "" {
			format = "json"
		}
		return execProfileInfo(ctx, agent.StringArg(args, "name"), format, w)
	})

	exec.Register(protocol.CmdProfileStart, func(ctx context.Context, args map[string]any, w io.Writer) error {
		return execProfileStart(ctx, agent.StringArg(args, "name"), agent.BoolArg(args, "dry_run"), 60*time.Second, w)
	})

	exec.Register(protocol.CmdProfileStop, func(ctx context.Context, args map[string]any, w io.Writer) error {
		return execProfileStop(ctx, agent.StringArg(args, "name"), w)
	})

	exec.Register(protocol.CmdProfileRm, func(ctx context.Context, args map[string]any, w io.Writer) error {
		// force=true: destructive actions from the panel require explicit intent in the request
		return execProfileRm(ctx, agent.StringArg(args, "name"), true, nil, w)
	})

	exec.Register(protocol.CmdMissionsPull, func(ctx context.Context, args map[string]any, w io.Writer) error {
		return execMissionsPull(ctx, agent.StringArg(args, "name"), agent.BoolArg(args, "dry_run"), w)
	})

	exec.Register(protocol.CmdUpdate, func(ctx context.Context, args map[string]any, w io.Writer) error {
		updated, err := execUpdate(ctx, version, w)
		if err != nil {
			return err
		}
		if !updated {
			return nil
		}
		fmt.Fprintln(w, "Restarting agent...")
		return agent.ErrRestartRequested
	})

	// Agent-only: there is no CLI equivalent for rebooting the host machine.
	exec.Register(protocol.CmdSystemReboot, func(ctx context.Context, args map[string]any, w io.Writer) error {
		return agent.RebootMachine(ctx, w)
	})

	return exec
}

func init() {
	rootCmd.AddCommand(agentCmd)
	agentCmd.Flags().String("url", "", "WebSocket URL of the web panel (required)")
	agentCmd.Flags().String("token", "", "shared secret token (visible in the process list; prefer --token-file or $ZEUS_TOKEN)")
	agentCmd.Flags().String("token-file", "", "read the shared secret token from this file")
	agentCmd.Flags().Bool("supervised", false, "after a self-update, exit with code 75 for a supervisor to restart the agent (also $ZEUS_SUPERVISED=1)")
	agentCmd.Flags().String("name", "", "agent name shown in the panel (default: hostname)")
	agentCmd.Flags().Duration("heartbeat", 1*time.Second, "heartbeat interval")
	agentCmd.Flags().Duration("reconnect", 5*time.Second, "first reconnect delay; doubles after each failed attempt")
	agentCmd.Flags().Duration("reconnect-max", agent.DefaultMaxReconnectDelay, "maximum reconnect delay")
	agentCmd.Flags().String("allow", "", `comma-separated scopes this agent accepts (default: all)
  Scopes: view, control, manage, update, system, all
    view    — profile.list, profile.info
    control — profile.start, profile.stop
    manage  — profile.new, profile.add, profile.rm, missions.pull
    update  — update
    system  — system.reboot (reboots the host machine; opt-in, not included in "all")
  Example: --allow view,control
  Example: --allow all,system`)
}
