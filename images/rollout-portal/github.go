package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHub reads a public repository's history to say what changed in an app
// between two builds. It uses the unauthenticated API (60 requests an hour per
// address), so every answer is cached: a pair of commits never changes.
type GitHub struct {
	base    string // https://api.github.com
	webBase string // https://github.com
	client  *http.Client
	changes *memo[[]CommitView]
	diffs   *memo[DiffStat]
}

func NewGitHub(base, webBase string) *GitHub {
	return &GitHub{base: strings.TrimRight(base, "/"), webBase: strings.TrimRight(webBase, "/"),
		client: &http.Client{Timeout: 10 * time.Second}, changes: newMemo[[]CommitView](time.Minute), diffs: newMemo[DiffStat](time.Minute)}
}

func (g *GitHub) CompareURL(repo, base, head string) string {
	return g.webBase + "/" + repo + "/compare/" + url.PathEscape(base) + "..." + url.PathEscape(head)
}

// Changes lists the commits that touch path between base (exclusive) and head
// (inclusive), newest first.
func (g *GitHub) Changes(ctx context.Context, repo, path, base, head string) ([]CommitView, error) {
	return g.changes.get(strings.Join([]string{repo, path, base, head}, "\x00"), func() ([]CommitView, error) {
		return g.fetchChanges(ctx, repo, path, base, head)
	})
}

type ghFile struct {
	Filename  string `json:"filename"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

type ghCompare struct {
	Status  string `json:"status"`
	Commits []struct {
		SHA string `json:"sha"`
	} `json:"commits"`
	Files []ghFile `json:"files"`
}

type ghCommit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Commit  struct {
		Message string `json:"message"`
		Author  struct {
			Date time.Time `json:"date"`
		} `json:"author"`
	} `json:"commit"`
}

const ghPage = 100

// maxPages bounds a walk through paged answers; 30 pages is 3,000 commits,
// far past any range between two releases of one app.
const maxPages = 30

// compare reads every page of a comparison. The compare API returns at most
// 100 commits per page, so a longer range needs the pages that follow.
func (g *GitHub) compare(ctx context.Context, repo, base, head string) (ghCompare, error) {
	var all ghCompare
	seen := map[string]bool{}
	for page := 1; page <= maxPages; page++ {
		var cmp ghCompare
		path := fmt.Sprintf("/repos/%s/compare/%s...%s?per_page=%d&page=%d", repo, url.PathEscape(base), url.PathEscape(head), ghPage, page)
		if err := g.get(ctx, path, &cmp); err != nil {
			return ghCompare{}, err
		}
		all.Status = cmp.Status
		if cmp.Status == "identical" || cmp.Status == "behind" {
			return ghCompare{Status: cmp.Status}, nil
		}
		all.Commits = append(all.Commits, cmp.Commits...)
		for _, f := range cmp.Files {
			if !seen[f.Filename] {
				seen[f.Filename] = true
				all.Files = append(all.Files, f)
			}
		}
		if len(cmp.Commits) < ghPage {
			break
		}
	}
	return all, nil
}

func (g *GitHub) fetchChanges(ctx context.Context, repo, path, base, head string) ([]CommitView, error) {
	cmp, err := g.compare(ctx, repo, base, head)
	if err != nil {
		return nil, err
	}
	if cmp.Status == "identical" || cmp.Status == "behind" {
		return []CommitView{}, nil
	}
	between := map[string]bool{}
	for _, c := range cmp.Commits {
		between[c.SHA] = true
	}
	// Commits touching the path are listed newest first from head, so the walk
	// can stop once every commit of the range has been passed.
	out := []CommitView{}
	remaining := len(between)
	for page := 1; page <= maxPages && remaining > 0; page++ {
		var touching []ghCommit
		if err := g.get(ctx, fmt.Sprintf("/repos/%s/commits?per_page=%d&page=%d&sha=%s&path=%s", repo, ghPage, page, url.QueryEscape(head), url.QueryEscape(path)), &touching); err != nil {
			return nil, err
		}
		for _, c := range touching {
			if !between[c.SHA] {
				continue
			}
			remaining--
			subject, _, _ := strings.Cut(c.Commit.Message, "\n")
			out = append(out, CommitView{SHA: c.SHA[:min(7, len(c.SHA))], Subject: subject, Date: c.Commit.Author.Date, URL: c.HTMLURL})
		}
		if len(touching) < ghPage {
			break
		}
	}
	return out, nil
}

// DiffStat counts the files, added lines and removed lines under path between
// base and head.
type DiffStat struct{ Files, Additions, Deletions int }

func (g *GitHub) Diff(ctx context.Context, repo, path, base, head string) (DiffStat, error) {
	return g.diffs.get(strings.Join([]string{repo, path, base, head}, "\x00"), func() (DiffStat, error) {
		cmp, err := g.compare(ctx, repo, base, head)
		if err != nil {
			return DiffStat{}, err
		}
		var d DiffStat
		prefix := strings.TrimSuffix(path, "/") + "/"
		for _, f := range cmp.Files {
			if path == "" || strings.HasPrefix(f.Filename, prefix) {
				d.Files++
				d.Additions += f.Additions
				d.Deletions += f.Deletions
			}
		}
		return d, nil
	})
}

func (g *GitHub) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &e)
		if resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return errors.New("GitHub's rate limit is used up: " + e.Message)
		}
		return fmt.Errorf("GitHub answered %s: %s", resp.Status, e.Message)
	}
	return json.Unmarshal(body, out)
}
