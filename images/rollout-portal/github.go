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
}

func NewGitHub(base, webBase string) *GitHub {
	return &GitHub{base: strings.TrimRight(base, "/"), webBase: strings.TrimRight(webBase, "/"),
		client: &http.Client{Timeout: 10 * time.Second}, changes: newMemo[[]CommitView](time.Minute)}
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

type ghCompare struct {
	Status  string `json:"status"`
	Commits []struct {
		SHA string `json:"sha"`
	} `json:"commits"`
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

func (g *GitHub) fetchChanges(ctx context.Context, repo, path, base, head string) ([]CommitView, error) {
	var cmp ghCompare
	if err := g.get(ctx, "/repos/"+repo+"/compare/"+url.PathEscape(base)+"..."+url.PathEscape(head)+"?per_page=100", &cmp); err != nil {
		return nil, err
	}
	if cmp.Status == "identical" || cmp.Status == "behind" {
		return []CommitView{}, nil
	}
	between := map[string]bool{}
	for _, c := range cmp.Commits {
		between[c.SHA] = true
	}
	var touching []ghCommit
	if err := g.get(ctx, "/repos/"+repo+"/commits?per_page=100&sha="+url.QueryEscape(head)+"&path="+url.QueryEscape(path), &touching); err != nil {
		return nil, err
	}
	out := []CommitView{}
	for _, c := range touching {
		if !between[c.SHA] {
			continue
		}
		subject, _, _ := strings.Cut(c.Commit.Message, "\n")
		out = append(out, CommitView{SHA: c.SHA[:min(7, len(c.SHA))], Subject: subject, Date: c.Commit.Author.Date, URL: c.HTMLURL})
	}
	return out, nil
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
