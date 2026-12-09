package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/slack-go/slack"
	"github.com/spf13/cobra"
	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
)

type task struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Title   string `json:"title"`
	Details string `json:"details,omitempty"`
}

const (
	pickupReaction         = "eyes"
	workingReaction        = "construction"
	doneReaction           = "white_check_mark"
	workingStatus          = "is working…"
	timelineMode           = "timeline"
	taskInProgress         = "in_progress"
	workingLineMaxRunes    = 50
	workingLineMaxMessages = 10
)

var (
	pickupLoading  = []string{"Reading the thread…"}
	arrivalLoading = []string{"Picked up…"}
)

type pickupResult struct {
	OK        bool   `json:"ok"`
	LineError string `json:"line_error,omitempty"`
}

type streamResult struct {
	postResult
	LineError string `json:"line_error,omitempty"`
}

func parseTask(flag string) (task, error) {
	parts := strings.SplitN(flag, "|", 4)
	if len(parts) < 3 {
		return task{}, fmt.Errorf("task %q needs id|status|title or id|status|title|details", flag)
	}
	t := task{ID: parts[0], Status: parts[1], Title: parts[2]}
	if len(parts) == 4 {
		t.Details = parts[3]
	}
	return t, nil
}

func streamChunks(plan string, tasks []task) []slack.StreamChunk {
	var chunks []slack.StreamChunk
	for _, t := range tasks {
		chunk := slack.NewTaskUpdateChunk(t.ID, t.Title)
		chunk.Status = slack.TaskCardStatus(t.Status)
		chunk.Details = t.Details
		chunks = append(chunks, chunk)
	}
	if plan != "" {
		chunks = append(chunks, slack.NewPlanUpdateChunk(plan))
	}
	return chunks
}

func currentStep(tasks []task) []string {
	for _, t := range slices.Backward(tasks) {
		if t.Status == taskInProgress {
			return []string{t.Title + "…"}
		}
	}
	return nil
}

func streamWords(plan string, tasks []task) string {
	words := make([]string, 0, 2*len(tasks)+1)
	words = append(words, plan)
	for _, t := range tasks {
		words = append(words, t.Title, t.Details)
	}
	return strings.TrimSpace(strings.Join(words, "\n"))
}

func fitWorkingLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= workingLineMaxRunes {
		return s
	}
	cut := workingLineMaxRunes - 1
	if r[cut] != ' ' {
		for i := cut - 1; i >= workingLineMaxRunes/2; i-- {
			if r[i] == ' ' {
				cut = i
				break
			}
		}
	}
	head := strings.TrimRight(string(r[:cut]), " ,;:-–—…")
	if head == "" {
		head = string(r[:workingLineMaxRunes-1])
	}
	return head + "…"
}

func workingLoadingMessages(loading []string) []string {
	if len(loading) == 0 {
		return nil
	}
	// slack-go sends loading_messages comma-joined, so a comma inside a line would split it into lines Slack rotates.
	lines := make([]string, 0, min(len(loading), workingLineMaxMessages))
	for _, line := range loading {
		fitted := fitWorkingLine(line)
		if fitted == "" {
			continue
		}
		lines = append(lines, strings.ReplaceAll(fitted, ",", "\u201a"))
		if len(lines) == workingLineMaxMessages {
			break
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return lines
}

func setWorkingLine(ctx context.Context, api slackAPI, id identity, channelID, threadTS, status string, loading []string) string {
	status = fitWorkingLine(status)
	var lines []string
	if status != "" {
		lines = workingLoadingMessages(loading)
	}
	params := slack.AssistantThreadsSetStatusParameters{ChannelID: channelID, ThreadTS: threadTS, Status: status, LoadingMessages: lines, Username: id.username(), IconURL: id.AvatarURL}
	if err := api.SetAssistantThreadsStatusContext(ctx, params); err != nil {
		return err.Error()
	}
	return ""
}

func (a *app) handlePickup(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.ChannelID == "" || b.TS == "" {
		return fail("pickup needs channel_id and ts (or a Slack url)")
	}
	if err := checkAgent(b.Agent); err != nil {
		return fail(err.Error())
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionReact, err))
	}
	id.Agent = b.Agent
	api := a.newAPI(id.Token)
	channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
	if err != nil {
		return fail(fallback(actionReact, err))
	}
	status, loading, shown, cleared := workingStatus, pickupLoading, workingReaction, []string{pickupReaction}
	if b.State != "" {
		loading = []string{b.State}
	}
	if b.Done {
		status, loading, shown, cleared = "", nil, doneReaction, []string{pickupReaction, workingReaction, inFlightReaction}
	}
	ref := slack.ItemRef{Channel: channelID, Timestamp: b.TS}
	err = a.joinAndRetry(hc.Ctx, api, channelID, func() error {
		return api.AddReactionContext(hc.Ctx, shown, ref)
	})
	if err != nil && errorCode(err) != "already_reacted" {
		return fail(fallback(actionReact, err))
	}
	for _, name := range cleared {
		if err := api.RemoveReactionContext(hc.Ctx, name, ref); err != nil && errorCode(err) != "no_reaction" {
			return fail(fallback(actionUnreact, err))
		}
	}
	if b.Done {
		if err := a.owed.answer(hc.Ctx, b.TS); err != nil {
			return fail(err.Error())
		}
		if err := a.poller.holds.settleOwnerMessage(hc.Ctx, ownerMessage{channelID: channelID, ts: b.TS}); err != nil {
			return fail(err.Error())
		}
	}
	thread, err := messageThreadOf(hc.Ctx, api, channelID, b)
	if err != nil {
		return fail(fmt.Sprintf("the working line is unchanged: cc-slack could not %v", err))
	}
	thread = cmp.Or(thread, b.TS)
	line := setWorkingLine(hc.Ctx, api, id, channelID, thread, status, loading)
	if line != "" && !b.Done {
		return fail(fmt.Sprintf("%s shows :construction:, but Slack refused the working line under thread %s: %s", b.TS, thread, line))
	}
	return ok(pickupResult{OK: true, LineError: line})
}

func (a *app) startStream(hc daemon.HandlerCtx, api slackAPI, id identity, channelID string, b opBody, chunks []slack.MsgOption) daemon.Reply {
	options := append(chunks, slack.MsgOptionTS(b.ThreadTS), slack.MsgOptionTaskDisplayMode(slack.TaskDisplayMode(timelineMode)), slack.MsgOptionUsername(id.username()), slack.MsgOptionIconURL(id.AvatarURL))
	var ticket hookTicket
	if channelID != id.DMChannelID {
		if b.Recipient == "" {
			return fail("stream needs recipient outside your DM with the app: the user id of the person the work is for, which Slack requires in a channel")
		}
		options = append(options, slack.MsgOptionRecipientTeamID(id.TeamID), slack.MsgOptionRecipientUserID(b.Recipient))
		w := write{action: approvePost, named: b.ChannelID, channelID: channelID, threadTS: b.ThreadTS, text: streamWords(b.Plan, b.Tasks)}
		spent, replay, err := a.authorize(hc, api, id, b.ticketSpend, w)
		if err != nil {
			return fail(err.Error())
		}
		if replay != nil {
			res := replay.result(true)
			res.ThreadTS = b.ThreadTS
			return ok(streamResult{postResult: res})
		}
		if err := a.claimReceipt(hc.Ctx, hc.DB, spent, w); err != nil {
			return fail(err.Error())
		}
		ticket = spent
	}
	var ts string
	err := a.writeAndRetry(hc.Ctx, api, id, channelID, func() (err error) {
		_, ts, err = api.StartStreamContext(hc.Ctx, channelID, options...)
		return err
	})
	if err != nil {
		return fail(a.slackFailed(hc, id, b.ticketSpend, ticket, actionWrite, err))
	}
	a.wrote(hc.Ctx, channelID, b.ThreadTS)
	if ticket.once() {
		if err := a.saveReceipt(hc.Ctx, hc.DB, receipt{TicketID: ticket.ID, ChannelID: channelID, TS: ts}); err != nil {
			return fail(fmt.Sprintf("started stream %s but could not record its receipt, so do not start it again: %v", ts, err))
		}
	}
	return ok(streamResult{
		postResult: postResult{ChannelID: channelID, TS: ts, ThreadTS: b.ThreadTS, TicketID: ticket.ID, Posted: true},
		LineError:  setWorkingLine(hc.Ctx, api, id, channelID, b.ThreadTS, workingStatus, currentStep(b.Tasks)),
	})
}

func (a *app) handleStream(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.ChannelID == "" || b.ThreadTS == "" {
		return fail("stream needs channel_id and thread_ts, plus ts to continue or stop a stream")
	}
	if err := checkAgent(b.Agent); err != nil {
		return fail(err.Error())
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(err.Error())
	}
	id.Agent = b.Agent
	api := a.newAPI(id.Token)
	channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
	if err != nil {
		return fail(err.Error())
	}
	var chunks []slack.MsgOption
	if changed := streamChunks(b.Plan, b.Tasks); len(changed) > 0 {
		chunks = append(chunks, slack.MsgOptionChunks(changed...))
	}
	if b.TS == "" {
		return a.startStream(hc, api, id, channelID, b, chunks)
	}
	res := streamResult{postResult: postResult{ChannelID: channelID, TS: b.TS, ThreadTS: b.ThreadTS}}
	if b.Stop {
		if _, _, err := api.StopStreamContext(hc.Ctx, channelID, b.TS, chunks...); err != nil {
			return fail(err.Error())
		}
		res.LineError = setWorkingLine(hc.Ctx, api, id, channelID, b.ThreadTS, "", nil)
		return ok(res)
	}
	if _, _, err := api.AppendStreamContext(hc.Ctx, channelID, b.TS, chunks...); err != nil {
		return fail(err.Error())
	}
	res.LineError = setWorkingLine(hc.Ctx, api, id, channelID, b.ThreadTS, workingStatus, currentStep(b.Tasks))
	return ok(res)
}

func pickupCmd(d cmd.Deps) *cobra.Command {
	var (
		f         messageFlags
		done      bool
		state     string
		agentName string
	)
	c := &cobra.Command{
		Use:   "pickup",
		Short: "Mark a message in progress with :construction: and show Slack's working line under its thread; --done marks it :white_check_mark: and takes the line away",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			body := f.body()
			body["done"] = done
			body["state"] = state
			body["agent"] = resolveAgent(agentName, os.Getenv)
			return runOp(c, d, f.sessionFlags, opPickup, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&f.ts, "ts", "", "the message you are looking at")
	c.Flags().BoolVar(&done, "done", false, "mark the message done and take the working line away")
	c.Flags().StringVar(&state, "state", "", "what the working line says you are doing now, such as \"Waiting for a subagent…\"")
	bindAgent(c, &agentName)
	return c
}

func streamCmd(d cmd.Deps) *cobra.Command {
	var (
		f         messageFlags
		recipient string
		plan      string
		taskFlags []string
		stop      bool
		agentName string
		spend     ticketSpend
	)
	c := &cobra.Command{
		Use:   "stream",
		Short: "Start, update, or stop the separate working steps in a thread, keeping the working line up",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			tasks := make([]task, 0, len(taskFlags))
			for _, flag := range taskFlags {
				t, err := parseTask(flag)
				if err != nil {
					return err
				}
				tasks = append(tasks, t)
			}
			body := f.body()
			body["recipient"] = recipient
			body["plan"] = plan
			body["tasks"] = tasks
			body["stop"] = stop
			body["agent"] = resolveAgent(agentName, os.Getenv)
			spend.fill(body)
			return runOp(c, d, f.sessionFlags, opStream, body)
		},
	}
	f.bind(c)
	c.Flags().StringVar(&f.ts, "ts", "", "the stream's message ts, to update or stop it; omit it to start one in --thread")
	c.Flags().StringVar(&recipient, "recipient", "", "outside your DM with the app, the user id of the person the work is for")
	c.Flags().StringVar(&plan, "plan", "", "the title above the steps")
	c.Flags().StringArrayVar(&taskFlags, "task", nil, "a task as id|status|title or id|status|title|details, with status pending, in_progress, complete, or error (repeatable)")
	c.Flags().BoolVar(&stop, "stop", false, "end the stream")
	bindAgent(c, &agentName)
	bindTicket(c, &spend)
	return c
}
