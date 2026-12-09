package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
)

func initFakeGitRepo(t *testing.T, dir string) string {
	t.Helper()
	gitDir := filepath.Join(dir, ".git")
	for _, sub := range []string{"objects", filepath.Join("refs", "cc-notes", "answers"), "cc-notes-managed"} {
		if err := os.MkdirAll(filepath.Join(gitDir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "cc-notes-managed", "authority-v3.db"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	return gitDir
}

func initFakeWorktree(t *testing.T, mainGitDir, wtDir string) {
	t.Helper()
	wtGitDir := filepath.Join(mainGitDir, "worktrees", "lane")
	if err := os.MkdirAll(wtGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGrantCacheCachesByStoreAndInvalidatesOnChange(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mainRepo := filepath.Join(root, "repo")
	wtRepo := filepath.Join(root, "wt")
	gitDir := initFakeGitRepo(t, mainRepo)
	initFakeWorktree(t, gitDir, wtRepo)
	answerRef := filepath.Join(gitDir, "refs", "cc-notes", "answers", "a1")
	if err := os.WriteFile(answerRef, []byte("1111111111111111111111111111111111111111\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	g := newGrantCache()
	g.run = func(_ context.Context, _, term string) ([]byte, error) {
		calls.Add(1)
		switch term {
		case grantLabel:
			return json.Marshal([]map[string]any{
				{"id": "a1", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"slack-grant:C0APPFOLLOW"}, "superseded_by": nil},
				{"id": "a2", "updated_at": "2026-10-16T20:16:12Z", "tags": []string{"slack-grant:C0OLDCHAN01"}, "superseded_by": "a3"},
				{"id": "a4", "updated_at": "2026-10-16T20:16:13Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
			})
		case revokeLabel:
			return json.Marshal([]map[string]any{
				{"id": "r1", "updated_at": "2026-10-17T01:00:00Z", "tags": []string{"slack-revoke:C0REVOKED01"}, "superseded_by": nil},
				{"id": "a1", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"slack-grant:C0APPFOLLOW"}, "superseded_by": nil},
			})
		default:
			t.Fatalf("unexpected search term %q", term)
			return nil, nil
		}
	}

	got, err := g.answers(t.Context(), mainRepo)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("ccn calls = %d, want 2 (grant + revoke)", calls.Load())
	}
	ids := make([]string, 0, len(got))
	for _, raw := range got {
		var meta grantAnswerMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, meta.ID)
	}
	if !slices.Equal(ids, []string{"a1", "r1"}) {
		t.Fatalf("filtered ids = %v, want [a1 r1]", ids)
	}

	if _, err := g.answers(t.Context(), wtRepo); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("worktree hit ran ccn again (calls = %d, want 2)", calls.Load())
	}

	if err := os.WriteFile(answerRef, []byte("2222222222222222222222222222222222222222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.answers(t.Context(), wtRepo); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 {
		t.Fatalf("answer ref mutation did not invalidate cache (calls = %d, want 4)", calls.Load())
	}

	if err := os.WriteFile(filepath.Join(gitDir, "cc-notes-managed", "authority-v3.db"), []byte("v2-larger"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.answers(t.Context(), mainRepo); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 6 {
		t.Fatalf("db mutation did not invalidate cache (calls = %d, want 6)", calls.Load())
	}

	nonGit := t.TempDir()
	empty, err := g.answers(t.Context(), nonGit)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 || calls.Load() != 6 {
		t.Fatalf("non-git dir got %d answers with %d calls, want 0 and 6", len(empty), calls.Load())
	}
}

func TestResolveStoreDirFollowsCCNotesStorageBinding(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	bound := filepath.Join(root, "storage")
	repoGit := initFakeGitRepo(t, repo)
	boundGit := initFakeGitRepo(t, bound)
	if err := os.WriteFile(filepath.Join(repoGit, "config"), []byte("[core]\n\tbare = false\n[cc-notes]\n\tstorage = "+bound+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := resolveStoreDir(repo)
	if !ok {
		t.Fatal("resolveStoreDir returned false")
	}
	want, err := filepath.EvalSymlinks(boundGit)
	if err != nil {
		want = boundGit
	}
	if got != want {
		t.Fatalf("store dir = %q, want %q", got, want)
	}
}

func TestGrantingChannelsExcludesRevokedSubtaggedAndBoardAnswers(t *testing.T) {
	t.Parallel()
	rows := []map[string]any{
		{"id": "1", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:C0GRANTED01"}},
		{"id": "2", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:C0REVOKED01"}},
		{"id": "3", "updated_at": "2026-10-16T11:00:00Z", "tags": []string{"slack-revoke:C0REVOKED01"}},
		{"id": "4", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:C0SUBTAG001", "slack-grant:C0SUBTAG001/threads"}},
		{"id": "5", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"board-answer", "slack-grant:C0BOARD0001"}},
		{"id": "6", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:solved"}},
		{"id": "7", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-revoke:C0REVOKEONLY"}},
	}
	raws := make([]json.RawMessage, 0, len(rows))
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		raws = append(raws, b)
	}
	got := grantingChannels(raws)
	if !slices.Equal(got, []string{"C0GRANTED01"}) {
		t.Fatalf("grantingChannels = %v, want [C0GRANTED01]", got)
	}
}
