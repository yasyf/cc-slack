package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	_ "time/tzdata"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
	"github.com/yasyf/cc-interact/delivery"
)

const (
	tokenPlaceholder      = "unset"
	captHookBinary        = "capt-hook"
	captHookReinstallWait = 30 * time.Second
	captHookReinstallPoll = 250 * time.Millisecond
	pacificLayout         = "2006-01-02 15:04"
)

var pacific = func() *time.Location {
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic(err)
	}
	return zone
}()

type sessionFlags struct {
	session string
	cwd     string
}

func (f *sessionFlags) bind(c *cobra.Command) {
	c.Flags().StringVar(&f.session, "session", cmp.Or(os.Getenv("CLAUDE_CODE_SESSION_ID"), os.Getenv(delivery.PiSessionEnv), os.Getenv(cursorSessionEnv)), "session id (defaults to $CLAUDE_CODE_SESSION_ID, $PI_SESSION_ID, or $CC_SLACK_SESSION_ID)")
	c.Flags().StringVar(&f.cwd, "cwd", "", "working directory (defaults to the current directory)")
}

func runOp(c *cobra.Command, d cmd.Deps, f sessionFlags, op daemon.Op, body map[string]any) error {
	reply, err := callOp(c, d, f, op, body)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(c.OutOrStdout(), string(reply))
	return err
}

func callOp(c *cobra.Command, d cmd.Deps, f sessionFlags, op daemon.Op, body map[string]any) (json.RawMessage, error) {
	scope := cwdOr(f.cwd)
	session, bcID := resolveCursorSession(c.Context(), f.session, scope, os.Getenv, false)
	if cursorBindOps[op] && bcID != "" {
		if existing, _ := body["cursor_agent_id"].(string); existing == "" {
			body["cursor_agent_id"] = bcID
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	reply, err := invoke(c.Context(), d, session, scope, op, raw)
	return reply.Body, err
}

func renderOp[T any](c *cobra.Command, d cmd.Deps, f sessionFlags, op daemon.Op, body map[string]any, asJSON bool, render func(io.Writer, T)) error {
	if asJSON {
		return runOp(c, d, f, op, body)
	}
	raw, err := callOp(c, d, f, op, body)
	if err != nil {
		return err
	}
	text, err := linesOf(raw, render)
	if err != nil {
		return err
	}
	_, err = io.WriteString(c.OutOrStdout(), text)
	return err
}

func linesOf[T any](raw json.RawMessage, render func(io.Writer, T)) (string, error) {
	var res T
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	var out strings.Builder
	w := tabwriter.NewWriter(&out, 0, 0, 2, ' ', 0)
	render(w, res)
	err := w.Flush()
	return out.String(), err
}

func sessionStartCmd(d cmd.Deps) *cobra.Command {
	return &cobra.Command{
		Use:    "session-start",
		Hidden: true,
		Short:  "SessionStart hook: create this window's cc-slack subject",
		Args:   cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(c.Context(), hookDeadline)
			defer cancel()
			in, err := readHookInput(c)
			if err != nil {
				return err
			}
			dir := cwdOr(in.dir())
			cursor := in.isCursor()
			session, bcID := resolveCursorSession(ctx, in.session(), dir, os.Getenv, cursor)
			if (cursor || inCursor(os.Getenv)) && session != "" {
				_ = saveSessionLease(dir, session, bcID)
			}
			reply, err := invoke(ctx, d, session, dir, opSessionStart, mustJSON(sessionStartBody{Source: in.Source, CursorAgentID: bcID}))
			if err != nil {
				return err
			}
			var res sessionStartResult
			if err := json.Unmarshal(reply.Body, &res); err != nil {
				return fmt.Errorf("session-start reply: %w", err)
			}
			if cursor {
				return writeCursorSessionStart(c.OutOrStdout(), session, res)
			}
			return writeWatchesBack(c.OutOrStdout(), res)
		},
	}
}

type hookInput struct {
	SessionID      string   `json:"session_id"`
	ConversationID string   `json:"conversation_id"`
	Cwd            string   `json:"cwd"`
	WorkspaceRoots []string `json:"workspace_roots"`
	TranscriptPath string   `json:"transcript_path"`
	Trigger        string   `json:"trigger"`
	Source         string   `json:"source"`
	TokensBefore   int64    `json:"tokens_before"`
}

func (in hookInput) session() string {
	return cmp.Or(in.SessionID, in.ConversationID)
}

func (in hookInput) dir() string {
	if in.Cwd != "" {
		return in.Cwd
	}
	if len(in.WorkspaceRoots) > 0 {
		return in.WorkspaceRoots[0]
	}
	return ""
}

func (in hookInput) isCursor() bool {
	return in.ConversationID != "" || len(in.WorkspaceRoots) > 0 || os.Getenv("CAPT_HOOK_PROVIDER") == "cursor"
}

func readHookInput(c *cobra.Command) (hookInput, error) {
	var in hookInput
	raw, err := io.ReadAll(c.InOrStdin())
	if err != nil || len(raw) == 0 {
		return in, err
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return in, fmt.Errorf("%s hook input: %w", c.Name(), err)
	}
	return in, nil
}

func writeCursorSessionStart(w io.Writer, session string, res sessionStartResult) error {
	out := map[string]any{}
	env := map[string]string{
		agentLabelEnv: cmp.Or(defaultAgentLabel(os.Getenv), cursorAgentLabel),
	}
	if session != "" {
		env[cursorSessionEnv] = session
	}
	out["env"] = env
	if res.WatchesBack > 0 {
		out["additional_context"] = fmt.Sprintf(
			"cc-slack brought back %d of this session's Slack watches after the restart, and anything sent while it was down arrives as usual. "+
				"Nothing already delivered comes again. There is nothing to re-arm by hand.",
			res.WatchesBack,
		)
	}
	return json.NewEncoder(w).Encode(out)
}

func writeWatchesBack(w io.Writer, res sessionStartResult) error {
	if res.WatchesBack == 0 {
		return nil
	}
	return json.NewEncoder(w).Encode(map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName": "SessionStart",
		"additionalContext": fmt.Sprintf("cc-slack brought back %d of this session's Slack watches after the restart, and anything sent while it was down arrives as usual. "+
			"Nothing already delivered comes again. There is nothing to re-arm by hand.", res.WatchesBack),
	}})
}

func loginCmd(d cmd.Deps) *cobra.Command {
	var (
		f          sessionFlags
		email      string
		repo       string
		configFlag string
		postOnly   bool
	)
	c := &cobra.Command{
		Use:   "login",
		Short: "Read the shared bot token and bind this machine to your Slack user, this checkout, and the cc-slack config",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			ctx := c.Context()
			if email == "" {
				resolved, err := gitEmail(ctx)
				if err != nil {
					return err
				}
				email = resolved
			}
			root, cfg, err := readConfig(ctx, f, repo, configFlag)
			if err != nil {
				return err
			}
			captHook, err := captHookPath()
			if err != nil {
				if cfg.Permissions.Enabled {
					return err
				}
				captHook = ""
			}
			params, err := readParameters(ctx, &cfg, postOnly)
			if err != nil {
				return err
			}
			if err := archiveStaleState(ctx); err != nil {
				return err
			}
			if postOnly {
				params.socketURL = ""
			}
			cfg.Pictures.KeyID, cfg.Pictures.Secret = params.pictureKeyID, params.pictureSecret
			return runOp(c, d, f, opLogin, map[string]any{
				"token": params.token, "email": email, "socket_url": params.socketURL,
				"avatar_key_id": params.avatarKeyID, "avatar_secret": params.avatarSecret,
				"repo_root": root, "orca_path": orcaPath(), "capt_hook_path": captHook, "config": cfg,
			})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&email, "email", "", "your Slack email (defaults to git config user.email)")
	c.Flags().StringVar(&repo, "repo", "", "checkout the message shortcut opens orca workspaces in (defaults to the main checkout of the current directory's repo)")
	c.Flags().BoolVar(&postOnly, "post-only", runtime.GOOS != "darwin", "never open the Slack socket, so this host posts and reads but takes no button taps (defaults on everywhere but macOS)")
	c.Flags().StringVar(&configFlag, "config", "", "cc-slack config file (defaults to $"+configEnv+", then the checkout's "+repoConfig+" over ~/.config/cc-slack/config.toml, then that file alone)")
	return c
}

func reloadCmd(d cmd.Deps) *cobra.Command {
	var (
		f          sessionFlags
		repo       string
		configFlag string
	)
	c := &cobra.Command{
		Use:   "reload",
		Short: "Re-read the cc-slack config into this machine's login, keeping its bot token, socket URL, and avatar key",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			_, cfg, err := readConfig(c.Context(), f, repo, configFlag)
			if err != nil {
				return err
			}
			return runOp(c, d, f, opReload, map[string]any{"config": cfg})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&repo, "repo", "", "checkout whose "+repoConfig+" to read (defaults to the main checkout of the current directory's repo)")
	c.Flags().StringVar(&configFlag, "config", "", "cc-slack config file (defaults to $"+configEnv+", then the checkout's "+repoConfig+" over ~/.config/cc-slack/config.toml, then that file alone)")
	return c
}

func readConfig(ctx context.Context, f sessionFlags, repo, configFlag string) (string, config, error) {
	root, err := repoRoot(ctx, cwdOr(f.cwd), repo)
	if err != nil {
		return "", config{}, err
	}
	files, err := configFiles(configFlag, root)
	if err != nil {
		return "", config{}, err
	}
	cfg, err := loadConfig(files...)
	if err != nil {
		return "", config{}, err
	}
	if err := cfg.resolveTokens(); err != nil {
		return "", config{}, err
	}
	return root, cfg, nil
}

func gitEmail(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "config", "user.email").Output()
	if err != nil {
		return "", fmt.Errorf("git config user.email: %w (pass --email)", err)
	}
	email := strings.TrimSpace(string(out))
	if email == "" {
		return "", errors.New("git config user.email is empty; pass --email")
	}
	return email, nil
}

func repoRoot(ctx context.Context, cwd, flag string) (string, error) {
	if flag != "" {
		return filepath.Abs(flag)
	}
	git := exec.CommandContext(ctx, "git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	git.Dir = cwd
	out, err := git.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-common-dir in %s: %w (run login inside the checkout, or pass --repo)", cwd, err)
	}
	common := strings.TrimSpace(string(out))
	if filepath.Base(common) != ".git" {
		return "", fmt.Errorf("%s is not a checkout's .git directory; pass --repo", common)
	}
	return filepath.Dir(common), nil
}

func orcaPath() string {
	path, err := exec.LookPath("orca")
	if err != nil {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		panic(err)
	}
	return abs
}

func captHookPath() (string, error) {
	path, err := exec.LookPath(captHookBinary)
	if err != nil {
		return "", fmt.Errorf("every Slack write spends a captain-hook ticket, and %s is not on PATH: install captain-hook, then rerun login: %w", captHookBinary, err)
	}
	return filepath.Abs(path)
}

type parameters struct {
	token         string
	socketURL     string
	avatarKeyID   string
	avatarSecret  string
	pictureKeyID  string
	pictureSecret string
}

func clearUnkeyedEnvBuckets(cfg *config) {
	if cfg.Avatars.enabled() && (os.Getenv(avatarKeyIDEnv) == "" || os.Getenv(avatarSigningEnv) == "") {
		cfg.Avatars = avatarConfig{}
	}
	if cfg.Pictures.enabled() && (os.Getenv(pictureKeyIDEnv) == "" || os.Getenv(pictureSecretEnv) == "") {
		cfg.Pictures = pictureConfig{}
	}
}

func readParameters(ctx context.Context, cfg *config, postOnly bool) (parameters, error) {
	if cfg.SSM == nil {
		return envParameters(*cfg, postOnly)
	}
	if os.Getenv(botEnv) != "" {
		clearUnkeyedEnvBuckets(cfg)
		return envParameters(*cfg, postOnly)
	}
	src := cfg.SSM
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(src.Region),
		awsconfig.WithCredentialsProvider(processcreds.NewProviderCommand(awsCLICredentials(src.Profile))),
	}
	if src.Profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(src.Profile))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return parameters{}, fmt.Errorf("load AWS config: %w", err)
	}
	client := ssm.NewFromConfig(awsCfg)
	var p parameters
	reads := map[string]*string{src.BotToken: &p.token, src.SocketURL: &p.socketURL}
	if cfg.Avatars.enabled() {
		reads[src.AvatarKeyID], reads[src.AvatarSecret] = &p.avatarKeyID, &p.avatarSecret
	}
	if cfg.Pictures.enabled() {
		reads[src.PictureKeyID], reads[src.PictureSecret] = &p.pictureKeyID, &p.pictureSecret
	}
	for name, value := range reads {
		if *value, err = readParameter(ctx, client, src.Profile, name); err != nil {
			return parameters{}, err
		}
	}
	return p, nil
}

func envParameters(cfg config, postOnly bool) (parameters, error) {
	p := parameters{
		token: os.Getenv(botEnv), socketURL: os.Getenv(socketURLEnv),
		avatarKeyID: os.Getenv(avatarKeyIDEnv), avatarSecret: os.Getenv(avatarSigningEnv),
		pictureKeyID: os.Getenv(pictureKeyIDEnv), pictureSecret: os.Getenv(pictureSecretEnv),
	}
	if p.token == "" || (!postOnly && p.socketURL == "") {
		if postOnly {
			return parameters{}, fmt.Errorf("login needs %s, or an [ssm] section in the cc-slack config", botEnv)
		}
		return parameters{}, fmt.Errorf("login needs %s and %s, or an [ssm] section in the cc-slack config", botEnv, socketURLEnv)
	}
	if postOnly {
		p.socketURL = ""
	}
	if cfg.Avatars.enabled() && (p.avatarKeyID == "" || p.avatarSecret == "") {
		return parameters{}, fmt.Errorf("[avatars] needs %s and %s, or an [ssm] section in the cc-slack config", avatarKeyIDEnv, avatarSigningEnv)
	}
	if cfg.Pictures.enabled() && (p.pictureKeyID == "" || p.pictureSecret == "") {
		return parameters{}, fmt.Errorf("[pictures] needs %s and %s, or an [ssm] section in the cc-slack config", pictureKeyIDEnv, pictureSecretEnv)
	}
	return p, nil
}

func awsCLICredentials(profile string) processcreds.NewCommandBuilderFunc {
	return func(ctx context.Context) (*exec.Cmd, error) {
		args := []string{"configure", "export-credentials", "--format", "process"}
		if profile != "" {
			args = append(args, "--profile", profile)
		}
		c := exec.CommandContext(ctx, "aws", args...)
		c.Stderr = os.Stderr
		return c, nil
	}
}

func readParameter(ctx context.Context, client *ssm.Client, profile, name string) (string, error) {
	out, err := client.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
	if err != nil {
		return "", fmt.Errorf("read SSM parameter %s with %s (sign in to AWS with a role that can read it, or set profile under [ssm] in the cc-slack config to an AWS profile that can): %w", name, awsProfile(profile), err)
	}
	value := aws.ToString(out.Parameter.Value)
	if value == tokenPlaceholder {
		return "", fmt.Errorf("%s still holds its placeholder: it has not been written yet", name)
	}
	return value, nil
}

func awsProfile(profile string) string {
	if profile == "" {
		return "the shell's AWS profile"
	}
	return "AWS profile " + profile
}

func whoamiCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	c := &cobra.Command{
		Use:   "whoami",
		Short: "Print the Slack identity cc-slack posts as",
		Args:  cobra.NoArgs,
		RunE:  func(c *cobra.Command, _ []string) error { return runOp(c, d, f, opWhoami, nil) },
	}
	f.bind(c)
	return c
}

type messageFlags struct {
	sessionFlags
	channelID string
	user      string
	threadTS  string
	ts        string
	url       string
}

func (f *messageFlags) bind(c *cobra.Command) {
	f.sessionFlags.bind(c)
	c.Flags().StringVar(&f.channelID, "channel", "", "Slack channel id, or a user id: yours for your DM with the app, anyone else's for the group DM of that person, you and the app")
	c.Flags().StringVar(&f.user, "user", "", "Slack user id, in place of --channel: yours for your DM with the app, anyone else's for the group DM of that person, you and the app")
	c.MarkFlagsMutuallyExclusive("channel", "user")
	c.Flags().StringVar(&f.threadTS, "thread", "", "thread parent ts")
	c.Flags().StringVar(&f.url, "url", "", "Slack permalink (fills channel, ts, and thread)")
}

func (f messageFlags) body() map[string]any {
	return map[string]any{"channel_id": cmp.Or(f.channelID, f.user), "thread_ts": f.threadTS, "ts": f.ts, "url": f.url}
}

func postCmd(d cmd.Deps, use, short string, op daemon.Op) *cobra.Command {
	var (
		f         messageFlags
		text      string
		textFile  string
		blocks    string
		files     []string
		agentName string
		broadcast bool
		noWatch   bool
		key       string
		spend     ticketSpend
	)
	c := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			if err := putText(body, f.cwd, text, textFile); err != nil {
				return err
			}
			body["files"] = absPaths(cwdOr(f.cwd), files)
			body["broadcast"] = broadcast
			body["no_watch"] = noWatch
			body["agent"] = resolveAgent(agentName, os.Getenv)
			putRequestKey(body, key)
			if err := putBlocks(body, f.cwd, blocks); err != nil {
				return err
			}
			spend.fill(body)
			return runOp(c, d, f.sessionFlags, op, body)
		},
	}
	f.bind(c)
	bindText(c, &text, &textFile, "message text")
	c.Flags().BoolVar(&broadcast, "broadcast", false, "also send the thread reply to the channel")
	c.Flags().BoolVar(&noWatch, "no-watch", false, "post without arming a watch on the message's thread; ignored in the operator's DM")
	bindAgent(c, &agentName)
	bindRequestKey(c, &key)
	bindTicket(c, &spend)
	bindFiles(c, &files)
	bindBlocks(c, &blocks)
	return c
}

func channelCmd(d cmd.Deps, op daemon.Op, action, short string) *cobra.Command {
	var (
		f                           sessionFlags
		channelID, url, name, topic string
		users                       []string
		spend                       ticketSpend
	)
	c := &cobra.Command{
		Use:   string(op),
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := map[string]any{"channel_id": channelID, "url": url, "name": name, "users": users, "topic": topic}
			spend.fill(body)
			return runOp(c, d, f, op, body)
		},
	}
	f.bind(c)
	if action == approveCreate {
		c.Flags().StringVar(&name, "name", "", "name of the channel to create")
	} else {
		c.Flags().StringVar(&channelID, "channel", "", "Slack channel id")
		c.Flags().StringVar(&url, "url", "", "Slack channel or message permalink (fills channel)")
	}
	switch action {
	case approveInvite:
		c.Flags().StringArrayVar(&users, "user", nil, "Slack user id to invite (repeatable)")
	case approveTopic:
		c.Flags().StringVar(&topic, "topic", "", "the channel's new topic")
	}
	bindTicket(c, &spend)
	return c
}

func revokeCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	c := &cobra.Command{
		Use:   "revoke <ticket_id>",
		Short: "Revoke a captain-hook ticket",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return runOp(c, d, f, opRevoke, map[string]any{"ticket_id": args[0]})
		},
	}
	f.bind(c)
	return c
}

func editCmd(d cmd.Deps) *cobra.Command {
	var f messageFlags
	var text, textFile, blocks string
	var files []string
	var spend ticketSpend
	c := &cobra.Command{
		Use:   "edit",
		Short: "Replace the text, and with --file the files, of a message the bot posted",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			if err := putText(body, f.cwd, text, textFile); err != nil {
				return err
			}
			body["files"] = absPaths(cwdOr(f.cwd), files)
			if err := putBlocks(body, f.cwd, blocks); err != nil {
				return err
			}
			spend.fill(body)
			return runOp(c, d, f.sessionFlags, opEdit, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&f.ts, "ts", "", "ts of the message to edit")
	bindText(c, &text, &textFile, "new message text")
	bindTicket(c, &spend)
	bindFiles(c, &files)
	bindBlocks(c, &blocks)
	return c
}

func deleteCmd(d cmd.Deps) *cobra.Command {
	var f messageFlags
	var spend ticketSpend
	c := &cobra.Command{
		Use:   "delete",
		Short: "Delete a message the bot posted",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			spend.fill(body)
			return runOp(c, d, f.sessionFlags, opDelete, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&f.ts, "ts", "", "ts of the message to delete")
	bindTicket(c, &spend)
	return c
}

func bindTicket(c *cobra.Command, s *ticketSpend) {
	c.Flags().StringVar(&s.TicketID, "ticket", "", "id of the captain-hook ticket covering this write; the Slack permission hook sets it and the hidden --ticket-* flags")
	for name, dest := range map[string]*string{"ticket-tree": &s.Tree, "ticket-agent": &s.Agent, "ticket-call": &s.Call, "ticket-fingerprint": &s.Fingerprint} {
		c.Flags().StringVar(dest, name, "", "set by the Slack permission hook")
		if err := c.Flags().MarkHidden(name); err != nil {
			panic(err)
		}
	}
}

func (s ticketSpend) fill(body map[string]any) {
	body["ticket_id"], body["ticket_tree"], body["ticket_agent"], body["ticket_call"], body["ticket_fingerprint"] = s.TicketID, s.Tree, s.Agent, s.Call, s.Fingerprint
}

func bindFiles(c *cobra.Command, files *[]string) {
	c.Flags().StringArrayVar(files, "file", nil, "file to attach, up to 1 GB (repeatable)")
}

func bindText(c *cobra.Command, text, textFile *string, usage string) {
	c.Flags().StringVar(text, "text", "", usage)
	c.Flags().StringVar(textFile, "text-file", "", "path to a file holding the "+usage+", in place of --text")
	c.MarkFlagsMutuallyExclusive("text", "text-file")
}

func putText(body map[string]any, cwd, text, textFile string) error {
	if textFile == "" {
		body["text"] = text
		return nil
	}
	raw, err := os.ReadFile(absPaths(cwdOr(cwd), []string{textFile})[0])
	if err != nil {
		return fmt.Errorf("read --text-file: %w", err)
	}
	body["text"] = strings.TrimRight(string(raw), "\n")
	return nil
}

func bindBlocks(c *cobra.Command, blocks *string) {
	c.Flags().StringVar(blocks, "blocks", "", "Block Kit blocks as a JSON array, or @path to a file holding one; --text stays the notification text")
}

func putBlocks(body map[string]any, cwd, value string) error {
	if value == "" {
		return nil
	}
	raw := []byte(value)
	if path, ok := strings.CutPrefix(value, "@"); ok {
		var err error
		if raw, err = os.ReadFile(absPaths(cwdOr(cwd), []string{path})[0]); err != nil {
			return fmt.Errorf("read --blocks: %w", err)
		}
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return fmt.Errorf("--blocks takes a JSON array of Block Kit blocks: %w", err)
	}
	body["blocks"] = blocks
	return nil
}

func absPaths(cwd string, paths []string) []string {
	dir, err := filepath.Abs(cwd)
	if err != nil {
		panic(err)
	}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		out = append(out, path)
	}
	return out
}

func reactionCmd(d cmd.Deps, use, short string, op daemon.Op) *cobra.Command {
	var f messageFlags
	var name string
	c := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			body["name"] = name
			return runOp(c, d, f.sessionFlags, op, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&f.ts, "ts", "", "message ts")
	c.Flags().StringVar(&name, "name", "", "emoji name")
	return c
}

func pinCmd(d cmd.Deps) *cobra.Command {
	var f messageFlags
	c := &cobra.Command{
		Use:   "pin",
		Short: "Pin a Slack message to its conversation as the bot, answering ok when it is already pinned",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f.sessionFlags, opPin, f.body())
		},
	}
	f.bind(c)
	c.Flags().StringVar(&f.ts, "ts", "", "message ts")
	return c
}

func threadCmd(d cmd.Deps) *cobra.Command {
	var f messageFlags
	var limit int
	var asJSON, raw, addressed bool
	var since string
	c := &cobra.Command{
		Use:   "thread",
		Short: "Print a Slack thread's messages, oldest first, a line each with its text whole",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			body["limit"] = limit
			body["raw"] = raw
			body["addressed"] = addressed
			body["since_ts"] = since
			return renderOp(c, d, f.sessionFlags, opThread, body, asJSON || raw, renderThread)
		},
	}
	f.bind(c)
	c.Flags().IntVar(&limit, "limit", defaultThreadLimit, "messages to print: the oldest newer than --since-ts, else the most recent")
	c.Flags().StringVar(&since, "since-ts", "", "print only messages newer than this Slack ts, or whole epoch seconds")
	c.Flags().BoolVar(&raw, "raw", false, "print JSON with the message --url names as Slack sends it, with its blocks, attachments and metadata")
	c.Flags().BoolVar(&addressed, "addressed", false, "also print whether your message --url names steers your sessions, as cc-slack routes it: steers, content or unclear, and why")
	c.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON result")
	return c
}

func historyCmd(d cmd.Deps) *cobra.Command {
	var (
		f              sessionFlags
		channelID, url string
		limit          int
		asJSON, raw    bool
	)
	c := &cobra.Command{
		Use:   "history",
		Short: "Print a Slack channel's most recent top-level messages, newest first",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := map[string]any{"channel_id": channelID, "url": url, "limit": limit, "raw": raw}
			return renderOp(c, d, f, opHistory, body, asJSON || raw, renderHistory)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&channelID, "channel", "", "Slack channel id, or a user id: yours for your DM with the app, anyone else's for the group DM of that person, you and the app")
	c.Flags().StringVar(&url, "url", "", "Slack channel or message permalink (fills channel)")
	c.Flags().BoolVar(&raw, "raw", false, "print JSON with the message --url names as Slack sends it, with its blocks, attachments and metadata")
	c.Flags().IntVar(&limit, "limit", defaultHistoryLimit, "most recent top-level messages to print")
	c.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON result")
	return c
}

func searchCmd(d cmd.Deps) *cobra.Command {
	var (
		f                              sessionFlags
		channelID, from, after, before string
		limit                          int
		asJSON                         bool
	)
	c := &cobra.Command{
		Use:   "search [words...]",
		Short: "Search Slack messages as you, newest first, with each match's permalink and whole text",
		Args:  cobra.ArbitraryArgs,
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"query": strings.Join(args, " "), "channel_id": channelID, "from": from, "after": after, "before": before, "limit": limit}
			if body["query"] == "" && from == "" && after == "" && before == "" {
				return errors.New("search needs words, --from, --after or --before")
			}
			return renderOp(c, d, f, opHistory, body, asJSON, renderHistory)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&channelID, "channel", "", "only messages in this Slack channel id, or a user id for your DM with the app")
	c.Flags().StringVar(&from, "from", "", "only messages from this user id or handle")
	c.Flags().StringVar(&after, "after", "", "only messages after this day, YYYY-MM-DD, as Slack's after: reads it")
	c.Flags().StringVar(&before, "before", "", "only messages before this day, YYYY-MM-DD, as Slack's before: reads it")
	c.Flags().IntVar(&limit, "limit", defaultHistoryLimit, "matches to print, up to 100")
	c.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON result")
	return c
}

func renderHistory(w io.Writer, res historyResult) {
	if res.Query != "" {
		_, _ = fmt.Fprintf(w, "search %q: %d of %d matches, newest first\n", res.Query, len(res.Messages), res.Total)
	}
	for _, m := range res.Messages {
		text, rest, _ := strings.Cut(m.Text, "\n")
		readLine(w, m, text)
		if res.Query != "" {
			indented(w, "  ", rest)
		}
	}
	if res.Partial {
		_, _ = fmt.Fprintf(w, "partial: ran out of time after the newest %d messages; ask for fewer\n", len(res.Messages))
	}
}

func renderThread(w io.Writer, res threadResult) {
	_, _ = fmt.Fprintf(w, "thread %s in %s\n", res.ThreadTS, res.ChannelID)
	for _, m := range res.Messages {
		text, rest, _ := strings.Cut(m.Text, "\n")
		readLine(w, m, text)
		indented(w, "  ", rest)
		for _, f := range m.Files {
			fileLine(w, "  ", f)
		}
		for _, s := range m.Shares {
			shareLines(w, "  ", s)
		}
		for _, u := range m.Unfurls {
			_, _ = fmt.Fprintf(w, "  unfurl: %s\n", u)
		}
		if len(m.Buttons) > 0 {
			_, _ = fmt.Fprintf(w, "  buttons: %s\n", strings.Join(m.Buttons, " | "))
		}
	}
	if res.Truncated {
		_, _ = fmt.Fprintln(w, "truncated: the thread holds more messages than these; read the rest with since_ts set to the last ts above, or a higher limit")
	}
	if a := res.Addressed; a != nil {
		_, _ = fmt.Fprintf(w, "addressed %s: %s, since %s\n", a.TS, a.To, a.Why)
	}
}

func readLine(w io.Writer, m readMessage, text string) {
	sec, _ := splitTS(m.TS)
	cells := []string{time.Unix(sec, 0).In(pacific).Format(pacificLayout), m.TS}
	if m.ChannelID != "" {
		cells = append(cells, m.ChannelID)
	}
	sender := m.UserName
	for _, flag := range []struct {
		name string
		set  bool
	}{{"from_claude", m.FromClaude}, {"from_bot", m.FromBot && !m.FromClaude}, {"from_user", m.FromUser}, {"dashboard", m.Dashboard}} {
		if flag.set {
			sender += " [" + flag.name + "]"
		}
	}
	replies := ""
	if m.ReplyCount > 0 {
		replies = fmt.Sprintf("%d replies", m.ReplyCount)
	}
	_, _ = fmt.Fprintln(w, strings.Join(append(cells, sender, replies, text), "\t"))
}

func indented(w io.Writer, indent, text string) {
	for line := range strings.Lines(text) {
		_, _ = fmt.Fprintf(w, "%s%s\n", indent, strings.TrimRight(line, "\n"))
	}
}

func fileLine(w io.Writer, indent string, f messageFile) {
	line := fmt.Sprintf("%sfile %s %s %s", indent, f.ID, f.Name, f.Mimetype)
	if f.Path != "" {
		line += ": " + f.Path
	}
	if f.PathError != "" {
		line += " (not downloaded: " + f.PathError + ")"
	}
	_, _ = fmt.Fprintln(w, line)
}

func shareLines(w io.Writer, indent string, s sharedMessage) {
	if s.Unreadable != "" {
		_, _ = fmt.Fprintf(w, "%sshared %s %s, unreadable: %s\n", indent, s.ChannelID, s.TS, s.Unreadable)
		return
	}
	_, _ = fmt.Fprintf(w, "%sshared %s %s from %s:\n", indent, s.ChannelID, s.TS, s.UserName)
	indented(w, indent+"  ", s.Text)
	for _, f := range s.Files {
		fileLine(w, indent+"  ", f)
	}
	for _, inner := range s.Shares {
		shareLines(w, indent+"  ", inner)
	}
}

func fileCmd(d cmd.Deps) *cobra.Command {
	var (
		f      sessionFlags
		out    string
		asJSON bool
	)
	c := &cobra.Command{
		Use:   "file <permalink | file id>",
		Short: "Download a Slack file attachment through the bot and print its path, mimetype, and size",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"file_id": args[0]}
			if strings.HasPrefix(args[0], "https://") {
				body = map[string]any{"url": args[0]}
			}
			if out != "" {
				body["out"] = absPaths(cwdOr(f.cwd), []string{out})[0]
			}
			return renderOp(c, d, f, opFile, body, asJSON, renderFile)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&out, "out", "", "path to write the file to (defaults to the daemon's files directory)")
	c.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON result")
	return c
}

func renderFile(w io.Writer, res fileResult) {
	_, _ = fmt.Fprintf(w, "%s\t%s\t%d\n", res.Path, res.Mimetype, res.Size)
}

func channelsCmd(d cmd.Deps) *cobra.Command {
	var (
		f      sessionFlags
		prefix string
		asJSON bool
	)
	c := &cobra.Command{
		Use:   "channels",
		Short: "List the unarchived public Slack channels and the private ones the bot is in",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return renderOp(c, d, f, opChannels, map[string]any{"prefix": prefix}, asJSON, renderChannels)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&prefix, "prefix", "", "only channels whose name starts with this prefix")
	c.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON result")
	return c
}

func renderChannels(w io.Writer, res channelsResult) {
	for _, ch := range res.Channels {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", ch.ID, ch.Name, time.Unix(ch.Created, 0).In(pacific).Format(pacificLayout))
	}
}

func usersCmd(d cmd.Deps) *cobra.Command {
	var (
		f      sessionFlags
		asJSON bool
	)
	c := &cobra.Command{
		Use:   "users <query>",
		Short: "List the active Slack users whose handle, display name, real name, or email contains the query, ignoring case, or the one a user id or exact email names",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return renderOp(c, d, f, opUsers, map[string]any{"query": args[0]}, asJSON, renderUsers)
		},
	}
	f.bind(c)
	c.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON result")
	return c
}

func renderUsers(w io.Writer, res usersResult) {
	for _, u := range res.Users {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", u.ID, u.Name, u.RealName, u.Email)
	}
}

func dmPeerCmd(d cmd.Deps) *cobra.Command {
	var (
		f              sessionFlags
		channelID, url string
	)
	c := &cobra.Command{
		Use:   "dm-peer",
		Short: "Print the one person a Slack DM reaches besides the bot and you, or an empty peer for any other conversation",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opDMPeer, map[string]any{"channel_id": channelID, "url": url})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&channelID, "channel", "", "Slack conversation id, or a user id")
	c.Flags().StringVar(&url, "url", "", "Slack channel or message permalink (fills channel)")
	return c
}

func channelInfoCmd(d cmd.Deps) *cobra.Command {
	var (
		f         sessionFlags
		channelID string
	)
	c := &cobra.Command{
		Use:   "channel-info",
		Short: "Print one Slack channel's name and earlier names, read once and held by the daemon",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opChannelInfo, map[string]any{"channel_id": channelID})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&channelID, "channel", "", "Slack channel id")
	return c
}

func redrawPRCardsCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var pr string
	var stored bool
	c := &cobra.Command{
		Use:   "redraw-pr-cards",
		Short: "Redraw every open PR card from the card command: in place, a card whose PRs regroup drawn over the newest card carrying them, which marks each other card of theirs replaced, unless it asks nothing, when each card carrying its PRs is edited in place; with --pr, every card listing that PR and its copies too, and its withdrawn cards, which come back in place when drawn under the waits id they were withdrawn from; answers once each is redrawn, and fails naming each card that stays as drawn; with --stored, every card listing a PR, open, answered, replaced or withdrawn, from what cc-slack keeps of it, never the card command, which the ref poll redraws in place in the background, after a restart or a Slack rate limit too; answers how many cards it will redraw",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opRedrawPRCards, map[string]any{"pr": pr, "stored": stored})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&pr, "pr", "", "pull request URL: redraw only that PR's cards")
	c.Flags().BoolVar(&stored, "stored", false, "redraw every card listing a PR in place from what cc-slack keeps of it")
	c.MarkFlagsMutuallyExclusive("pr", "stored")
	return c
}

func drawPRLinesCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	c := &cobra.Command{
		Use:   "draw-pr-lines",
		Short: "Write each PR's head and staging lines, a JSON array of PR rows with their url on stdin, onto every row of that PR on a card neither replaced nor withdrawn, and redraw each card it changed in place in the background, keeping its buttons; answers how many rows changed",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var lines []cardPR
			if err := json.NewDecoder(c.InOrStdin()).Decode(&lines); err != nil {
				return fmt.Errorf("draw-pr-lines reads a JSON array of PR rows on stdin: %w", err)
			}
			return runOp(c, d, f, opDrawPRLines, map[string]any{"lines": lines})
		},
	}
	f.bind(c)
	return c
}

func withdrawPRCardCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var pr, reason, via string
	c := &cobra.Command{
		Use:   "withdraw-pr-card",
		Short: "Withdraw every open tap card that carries a pull request, a stack's included, in place: Withdrawn and the reason replace its buttons, and a late tap records nothing; a card already withdrawn under another reason is redrawn in place with this one",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opWithdrawPRCard, map[string]any{"pr": pr, "reason": reason, "via": via})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&pr, "pr", "", "pull request URL: every open card carrying it is withdrawn")
	c.Flags().StringVar(&reason, "reason", "", "why the card no longer stands, shown on it after Withdrawn")
	c.Flags().StringVar(&via, "via", "", "permalink of the user's message the reason quotes, which the reason links to")
	_ = c.MarkFlagRequired("pr")
	_ = c.MarkFlagRequired("reason")
	return c
}

func moveCardCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var url, channel string
	c := &cobra.Command{
		Use:   "move-card",
		Short: "Post an open card anew at the root of one of your operator channels under its own waits id, with the sessions that hold its thread, and edit the old card to Moved to and a link in place of its buttons; prints the new card's permalink",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opMoveCard, map[string]any{"url": url, "channel_id": channel})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&url, "url", "", "permalink of the open card to move")
	c.Flags().StringVar(&channel, "channel", "", "id of the operator channel the card moves to")
	_ = c.MarkFlagRequired("url")
	_ = c.MarkFlagRequired("channel")
	return c
}

func operatorChannelCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var rename, purpose string
	c := &cobra.Command{
		Use:   "operator-channel <name>",
		Short: "Create a private channel as you with the bot in it, which cc-slack then treats as it treats your DM, and print its id; with --rename, rename that operator channel to <name> instead, and with --purpose also set its description",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if purpose != "" && rename == "" {
				return errors.New("--purpose needs --rename <channel id>")
			}
			return runOp(c, d, f, opOperatorChan, map[string]any{"name": args[0], "channel_id": rename, "purpose": purpose})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&rename, "rename", "", "id of the operator channel to rename to <name>, as you; its current name renames nothing")
	c.Flags().StringVar(&purpose, "purpose", "", "with --rename, the operator channel's new description, set as you")
	return c
}

func dmOwedCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	c := &cobra.Command{
		Use:   "dm-owed",
		Short: "Print your replies in the DM and operator channels that no bot or agent has answered in their thread yet, from stored state",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opDMOwed, map[string]any{})
		},
	}
	f.bind(c)
	return c
}

func followCmd(d cmd.Deps) *cobra.Command {
	var f messageFlags
	var owner string
	c := &cobra.Command{
		Use:   "follow",
		Short: "Watch a Slack thread or channel for new messages",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			body["owner"] = owner
			return runOp(c, d, f.sessionFlags, opFollow, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&owner, "owner", "", "agent id that owns the watch (empty for the top-level session)")
	return c
}

func subscribeCmd(d cmd.Deps) *cobra.Command {
	var (
		f     messageFlags
		owner string
		kinds []string
		match string
	)
	c := &cobra.Command{
		Use:   "subscribe",
		Short: "Subscribe to a Slack channel's alerts, releases or posts as one-line events",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			body["owner"], body["kinds"], body["match"] = owner, kinds, match
			return runOp(c, d, f.sessionFlags, opFollow, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&owner, "owner", "", "agent id that owns the subscription (empty for the top-level session)")
	c.Flags().StringSliceVar(&kinds, "kind", nil, "alerts, releases or posts; repeat or comma-separate")
	c.Flags().StringVar(&match, "match", "", "keep only lines containing this, such as a monitor id or a word of its name")
	_ = c.MarkFlagRequired("kind")
	return c
}

func unfollowCmd(d cmd.Deps) *cobra.Command {
	var f messageFlags
	c := &cobra.Command{
		Use:   "unfollow [watch_id]",
		Short: "Stop a Slack watch, by its id or by --channel and --thread or --url",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			body := f.body()
			if len(args) == 1 {
				watchID, err := strconv.ParseInt(args[0], 10, 64)
				if err != nil {
					return fmt.Errorf("watch id %q: %w", args[0], err)
				}
				body["watch_id"] = watchID
			}
			return runOp(c, d, f.sessionFlags, opUnfollow, body)
		},
	}
	f.bind(c)
	return c
}

func followsCmd(d cmd.Deps) *cobra.Command {
	var (
		f      sessionFlags
		asJSON bool
	)
	c := &cobra.Command{
		Use:   "follows",
		Short: "List a session's active Slack watches, channel follows first, from stored state",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return renderOp(c, d, f, opFollows, map[string]any{}, asJSON, renderFollows)
		},
	}
	f.bind(c)
	c.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON result")
	return c
}

func renderFollows(w io.Writer, res followsResult) {
	_, _ = fmt.Fprintf(w, "session %s: %d active watches\n", res.Session, len(res.Watches))
	for _, f := range res.Watches {
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", f.WatchID, f.Kind, f.ChannelID, f.ThreadTS, f.Owner, time.Unix(f.Created, 0).In(pacific).Format(pacificLayout))
	}
}

func dmStatusCmd(d cmd.Deps) *cobra.Command {
	var (
		f         sessionFlags
		thread    string
		blocks    string
		card      string
		agentName string
		files     []string
		rootOnly  bool
		mirrored  bool
		about     string
		drive     string
		asHolder  bool
		tapPRs    []string
		key       string
		channel   string
		dryRun    bool
	)
	c := &cobra.Command{
		Use:   "dm-status [text]",
		Short: "Post status to your DM with the app, as a top-level message with its own thread",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"thread_ts": thread, "files": absPaths(cwdOr(f.cwd), files), "agent": resolveAgent(agentName, os.Getenv), "root_only": rootOnly, "mirrored": mirrored, "about": about, "drive": drive, "as_holder": asHolder, "tap_prs": tapPRs, "channel_id": channel, "dry_run": dryRun}
			if len(args) > 0 {
				body["text"] = args[0]
			}
			putRequestKey(body, key)
			if err := putBlocks(body, f.cwd, blocks); err != nil {
				return err
			}
			if err := putCard(body, f.cwd, card); err != nil {
				return err
			}
			return runOp(c, d, f, opDMStatus, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&thread, "thread", "", "ts of a DM message to post under, card or text; its replies reach this session")
	bindFiles(c, &files)
	bindBlocks(c, &blocks)
	c.Flags().StringVar(&card, "card", "", "status card as a JSON object, or @path to a file holding one, in place of text")
	c.Flags().BoolVar(&rootOnly, "root-only", false, "redraw this session's one root card with --card, posting it at the DM root the first time")
	c.Flags().BoolVar(&mirrored, "mirrored", false, "the waiting card already sits on a cc-present board; post it without telling the board, with any --file images on the card")
	c.Flags().StringVar(&about, "about", "", "waits id of the waiting card this text reply is about; the reply lands in that card's thread")
	c.Flags().StringVar(&drive, "drive", "", "the drive this session works for, shown in the bot's name as <display name> (<agent> · <drive>); while it hears the DM, a DM holder of that drive leaves replies under its posts to it, and a line waiting on the user with no card posts, since the drive's say judges it")
	c.Flags().BoolVar(&asHolder, "as-holder", false, "post, bind the thread and find earlier cards as the session holding the DM, or the operator channel --channel names, when it works for --drive, so the user's replies under the post reach that session; else as this session. Either way it answers none of the user's messages above it in its thread, as an ack or a report on the holder's behalf does")
	c.Flags().StringArrayVar(&tapPRs, "tap-pr", nil, "URL of a pull request waiting on the user's tap, to draw its one card with buttons; repeatable. With no text, it only draws: the card is redrawn where it sits, or first posted under --thread. With text under --thread, the card goes right under the post and the open card it replaces says so. A link in the text or card draws none")
	c.Flags().StringVar(&channel, "channel", "", "id of an operator channel from cc-slack operator-channel to post in, as in the DM; the DM when unset")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "with --tap-pr and no text, draw each card as it would post and print its verdict and blocks as JSON, posting nothing")
	bindAgent(c, &agentName)
	bindRequestKey(c, &key)
	return c
}

func cardFoldCmd(d cmd.Deps) *cobra.Command {
	var (
		f           sessionFlags
		waits, card string
	)
	c := &cobra.Command{
		Use:   "card-fold",
		Short: "Collapse a card cc-slack posted in place to its question and settled line, without deleting it",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opCardFold, map[string]any{"waits": waits, "url": card})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&card, "card", "", "the card's Slack permalink, its first page's for a split card")
	c.Flags().StringVar(&waits, "waits", "", "optional id the card was posted under; each page posted with it as its parent folds too")
	return c
}

func cardAnswerCmd(d cmd.Deps) *cobra.Command {
	var (
		f                                                        sessionFlags
		waits, card, label, via, surface, replaces, boardSession string
		other, settled, gone                                     bool
	)
	c := &cobra.Command{
		Use:   "card-answer",
		Short: "Answer a waiting status card from another surface, such as a cc-present board",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opCardAnswer, map[string]any{"waits": waits, "url": card, "label": label, "other": other, "settled": settled, "withdrawn": gone, "via": via, "surface": surface, "replaces": replaces, "board_session": boardSession})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&waits, "waits", "", "the id you know the card by, such as its waits id or a board's id; --card finds the card")
	c.Flags().StringVar(&card, "card", "", "the waiting card's Slack permalink, which finds the card whichever session posted it")
	c.Flags().StringVar(&label, "label", "", "the answer: one of the card's options, or the written-in text with --other")
	c.Flags().BoolVar(&other, "other", false, "the label is a written-in answer, not one of the card's options")
	c.Flags().StringVar(&via, "via", "", "url of the surface the answer came from; the card and the capture name it")
	c.Flags().StringVar(&surface, "surface", "", "dashboard when the answer came from a drive dashboard; empty for a cc-present board")
	c.Flags().StringVar(&boardSession, "board-session", "", "session that already received this answer from the cc-present board, so cc-slack skips delivering slack.action to it")
	c.Flags().BoolVar(&settled, "settled", false, "the question was settled by what happened, such as the pull request landing: the card shows the written-in label and no session hears a tap")
	c.Flags().BoolVar(&gone, "withdrawn", false, "the question was withdrawn: the card shows the label as the reason and no session hears a tap")
	c.Flags().StringVar(&replaces, "replaces", "", "Slack action ts of the tap a --settled write-in replaces: the card drops that tap's answer and its Undo first")
	return c
}

func cardReopenCmd(d cmd.Deps) *cobra.Command {
	var (
		f                       sessionFlags
		card, reply, answeredOn string
	)
	c := &cobra.Command{
		Use:   "card-reopen",
		Short: "Reopen an answered card so it waits again: a button answer while its Undo shows, one taken from the user's reply in its thread, or a PR card's answer given on another surface",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if reply != "" && answeredOn != "" {
				return errors.New("card-reopen takes --reply or --answered-on, not both")
			}
			return runOp(c, d, f, opCardReopen, map[string]any{"url": card, "via": cmp.Or(reply, answeredOn)})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&card, "card", "", "the answered card's Slack permalink")
	c.Flags().StringVar(&reply, "reply", "", "permalink of the user's reply in the card's thread whose words the card shows as its answer; without it or --answered-on, the card's button answer is undone while its Undo shows")
	c.Flags().StringVar(&answeredOn, "answered-on", "", "url of the surface a PR card's answer was given on, such as a drive dashboard's: the card takes that answer back and offers its buttons again, while an answer given in Slack stays")
	return c
}

func dmRelayCmd(d cmd.Deps) *cobra.Command {
	var (
		f          sessionFlags
		text, card string
	)
	c := &cobra.Command{
		Use:   "dm-relay",
		Short: "Post words typed on a drive dashboard in your DM, marked as yours, and route them as your DM",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opDMRelay, map[string]any{"text": text, "url": card})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&text, "text", "", "the words, as typed")
	c.Flags().StringVar(&card, "under", "", "permalink of the DM message to reply under; empty starts a new message")
	return c
}

func bindAgent(c *cobra.Command, name *string) {
	c.Flags().StringVar(name, "agent", "", "agent writing the post, shown after your name as <display name> (<agent>): claude, codex, cursor (default agent)")
}

func bindRequestKey(c *cobra.Command, key *string) {
	c.Flags().StringVar(key, "request-key", "", "key naming this post on every call that makes it, opening with the unix milliseconds it was minted at, such as 1794595135624-mydrive.697167: Slack is read for the key first, and a post Slack already holds under it is answered instead of posted again")
}

func putRequestKey(body map[string]any, key string) {
	if key != "" {
		body["request_key"] = key
	}
}

func putCard(body map[string]any, cwd, value string) error {
	if value == "" {
		return nil
	}
	raw := []byte(value)
	if path, ok := strings.CutPrefix(value, "@"); ok {
		var err error
		if raw, err = os.ReadFile(absPaths(cwdOr(cwd), []string{path})[0]); err != nil {
			return fmt.Errorf("read --card: %w", err)
		}
	}
	var card statusCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return fmt.Errorf("--card takes a JSON status card: %w", err)
	}
	body["card"] = card
	return nil
}
