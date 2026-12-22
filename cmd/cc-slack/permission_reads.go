package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
)

const opPermissionReads daemon.Op = "permission-reads"

type permissionPart struct {
	OK    json.RawMessage `json:"ok,omitempty"`
	Error string          `json:"error,omitempty"`
}

type roomsAnnouncedResult struct {
	AnnouncedIn []string          `json:"announced_in"`
	Failed      map[string]string `json:"failed,omitempty"`
}

type permissionReadsResult struct {
	DMPeer        *permissionPart `json:"dm_peer"`
	Grants        *permissionPart `json:"grants"`
	Answers       *permissionPart `json:"answers"`
	RankedAnswers *permissionPart `json:"ranked_answers"`
	Board         *permissionPart `json:"board,omitempty"`
	ChannelInfo   *permissionPart `json:"channel_info,omitempty"`
	Rooms         *permissionPart `json:"rooms,omitempty"`
	Thread        *permissionPart `json:"thread,omitempty"`
	ThreadSeen    *permissionPart `json:"thread_seen,omitempty"`
}

func partFromReply(r daemon.Reply) *permissionPart {
	if !r.OK {
		return &permissionPart{Error: r.Error}
	}
	return &permissionPart{OK: r.Body}
}

func (a *app) permissionRoomsFor(ctx context.Context, db *sql.DB, room string, grantsAnswers []json.RawMessage, grantsReply daemon.Reply) daemon.Reply {
	if !roomChannelPattern.MatchString(room) {
		return ok(roomsAnnouncedResult{AnnouncedIn: []string{}})
	}
	if !grantsReply.OK {
		return grantsReply
	}
	candidates := slices.DeleteFunc(grantedChannels(grantsAnswers, true), func(ch string) bool { return ch == room })
	if len(candidates) == 0 {
		return ok(roomsAnnouncedResult{AnnouncedIn: []string{}})
	}
	id, err := loadIdentity(ctx, db)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	roomsCtx, cancel := context.WithTimeout(ctx, historyBudget)
	defer cancel()
	return ok(a.rooms.announcedIn(roomsCtx, id, candidates, room))
}

func channelNames(info channelInfo) []string {
	names := make([]string, 0, 1+len(info.PreviousNames))
	if info.Name != "" {
		names = append(names, info.Name)
	}
	for _, prev := range info.PreviousNames {
		if prev != "" {
			names = append(names, prev)
		}
	}
	return names
}

func boardTagForPeer(tag string, peer dmPeerResult, ok bool) string {
	if !ok || peer.Peer == "" {
		return tag
	}
	rest, found := strings.CutPrefix(tag, "board-card:slack:")
	if !found {
		return tag
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 {
		return tag
	}
	return "board-card:slack:" + peer.Peer + "::" + parts[2]
}

func (a *app) handlePermissionReads(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	repo := cmp.Or(b.RepoRoot, hc.Scope)
	var (
		res permissionReadsResult
		wg  sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		peerRes, peerReply := a.dmPeerFor(hc.Ctx, hc.DB, b.ChannelID)
		res.DMPeer = partFromReply(peerReply)
		channels := []string{b.ChannelID}
		var names []string
		if peerReply.OK {
			switch {
			case peerRes.Peer == "":
				info, infoReply := a.channelInfoFor(hc.Ctx, hc.DB, b.ChannelID)
				res.ChannelInfo = partFromReply(infoReply)
				if infoReply.OK {
					names = channelNames(info)
				}
			case peerRes.Peer != b.ChannelID:
				channels = append(channels, peerRes.Peer)
			}
		}
		limit := b.Limit
		if limit <= 0 {
			limit = permissionAnswersLimit
		}
		allReply, rankedReply := a.placeAnswersFor(hc.Ctx, repo, channels, names, b.Query, limit)
		res.Answers = partFromReply(allReply)
		res.RankedAnswers = partFromReply(rankedReply)
		if b.Tag != "" {
			res.Board = partFromReply(a.answersFor(hc.Ctx, repo, boardTagForPeer(b.Tag, peerRes, peerReply.OK), ""))
		}
	}()
	go func() {
		defer wg.Done()
		grantsAnswers, grantsReply := a.grantsFor(hc.Ctx, repo)
		res.Grants = partFromReply(grantsReply)
		if b.ThreadTS == "" {
			res.Rooms = partFromReply(a.permissionRoomsFor(hc.Ctx, hc.DB, b.ChannelID, grantsAnswers, grantsReply))
		}
	}()
	if b.ThreadTS != "" && b.ChannelID != "" {
		wg.Add(2)
		go func() {
			defer wg.Done()
			res.Thread = partFromReply(a.threadFor(hc.Ctx, hc.DB, b.ChannelID, b.ThreadTS))
		}()
		go func() {
			defer wg.Done()
			res.ThreadSeen = partFromReply(a.threadSeenFor(hc, b))
		}()
	}
	wg.Wait()
	return ok(res)
}

func permissionReadsCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var repo, channel, thread, tag, owner, since, query string
	c := &cobra.Command{
		Use:    "permission-reads",
		Hidden: true,
		Short:  "Fetch all daemon reads needed for one Slack-write permission check",
		Args:   cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opPermissionReads, map[string]any{
				"repo_root":  cmp.Or(repo, cwdOr(f.cwd)),
				"channel_id": channel,
				"thread_ts":  thread,
				"tag":        tag,
				"owner":      owner,
				"since_ts":   since,
				"query":      query,
			})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&repo, "repo", "", "git repository or worktree path (defaults to the current directory)")
	c.Flags().StringVar(&channel, "channel", "", "Slack conversation id, or a user id")
	c.Flags().StringVar(&thread, "thread", "", "Slack thread ts (omits rooms when non-empty)")
	c.Flags().StringVar(&tag, "tag", "", "exact cc-notes tag for the board part (omits board when empty)")
	c.Flags().StringVar(&owner, "owner", "", "the agent id the message reached, empty for the top-level session")
	c.Flags().StringVar(&since, "since", "", "count the thread's cached messages newer than this ts")
	c.Flags().StringVar(&query, "query", "", "write text used to rank candidate answers")
	return c
}
