package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// rolloutDemoSection is the 1.1.0 section scripts/release-image wrote to
// images/rollout-demo/CHANGELOG.md from the app's real commits.
const rolloutDemoSection = `## 1.1.0 - 2026-12-23

### New
- Hand-picked colour and a split banner layout per release
- Announce the serving version in a full-width banner

### Fixed
- Switch the banner only on a clear majority
- Let the version answering most requests drive the banner
- Give the split banner its own class and tighten publish inputs

### Maintenance
- Update golang:1.27-alpine docker digest to 8a75a68, and 1 more update
`

func TestParseChangelogReadsVersionDateAndGroups(t *testing.T) {
	rel, ok := parseChangelog(rolloutDemoSection)
	if !ok || rel.Version != "1.1.0" || rel.Date != "2026-12-23" || len(rel.Groups) != 3 {
		t.Fatalf("release = %+v ok=%v", rel, ok)
	}
	want := map[string]int{"New": 2, "Fixed": 3, "Maintenance": 1}
	for _, g := range rel.Groups {
		if len(g.Entries) != want[g.Name] {
			t.Errorf("group %s has %d entries, want %d", g.Name, len(g.Entries), want[g.Name])
		}
	}
	if rel.Groups[1].Entries[0] != "Switch the banner only on a clear majority" {
		t.Errorf("fixed entry = %q", rel.Groups[1].Entries[0])
	}
	if _, ok := parseChangelog("not a changelog"); ok {
		t.Error("text without a version heading parsed")
	}
}

// fakeRange serves a 169-commit comparison the way api.github.com pages it:
// 100 commits, then 69. The seven commits that touch the app sit on both
// pages (positions 4, 30, 55, 90, 101, 130 and 168).
func fakeRange(t *testing.T) *GitHub {
	t.Helper()
	appAt := map[int]bool{4: true, 30: true, 55: true, 90: true, 101: true, 130: true, 168: true}
	sha := func(i int) string { return fmt.Sprintf("%040x", i+1) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/compare/"):
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			lo, hi := (page-1)*100, min(page*100, 169)
			var cs []string
			for i := lo; i < hi; i++ {
				cs = append(cs, fmt.Sprintf(`{"sha":%q}`, sha(i)))
			}
			fmt.Fprintf(w, `{"status":"ahead","commits":[%s],"files":[{"filename":"images/app/main.go","additions":90,"deletions":4},{"filename":"README.md","additions":8,"deletions":1}]}`, strings.Join(cs, ","))
		case r.URL.Path == "/repos/o/r/commits":
			var cs []string
			for i := 168; i >= 0; i-- {
				if appAt[i] {
					cs = append(cs, fmt.Sprintf(`{"sha":%q,"html_url":"https://github.com/o/r/commit/%s","commit":{"message":"feat(app): change %d","author":{"date":"2026-12-20T10:00:00Z"}}}`, sha(i), sha(i), i))
				}
			}
			fmt.Fprintf(w, "[%s]", strings.Join(cs, ","))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return NewGitHub(srv.URL, "https://github.com")
}

// Intent: reading every page of the compare so ranges over 100 commits are
// complete (rollout-demo 1.0.0 to 1.1.0 spans 169 and showed one).
func TestChangesOverOneHundredCommitsListsEveryAppCommit(t *testing.T) {
	got, err := fakeRange(t).Changes(context.Background(), "o/r", "images/app", "prodrev", "devrev")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Fatalf("listed %d app commits, want all 7: %+v", len(got), got)
	}
	// Commit 101 is the first of the compare's second page; the old reader never saw it.
	if got[2].Subject != "feat(app): change 101" || got[0].Subject != "feat(app): change 168" {
		t.Errorf("order or content wrong: %+v", got)
	}
}

// fakeReleases serves rollout-demo's two published releases: tags list, then
// per tag a manifest and a config blob whose labels carry the changelog.
func fakeReleases(t *testing.T) *Registry {
	t.Helper()
	labels := map[string]string{
		"1.0.0": `{"org.opencontainers.image.version":"1.0.0","org.opencontainers.image.revision":"prodrev"}`,
		"1.1.0": `{"org.opencontainers.image.version":"1.1.0","org.opencontainers.image.revision":"devrev","dev.kleinsorge.rollout-demo.note":"Every page now announces the version that served it","dev.kleinsorge.changelog":` + strconv.Quote(rolloutDemoSection) + `}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			_, _ = w.Write([]byte(`{"token":"t","expires_in":300}`))
		case r.URL.Path == "/v2/o/rollout-demo/tags/list":
			_, _ = w.Write([]byte(`{"tags":["1.0.0","sha256-aaaa","1.1.0","sha256-bbbb"]}`))
		case strings.HasPrefix(r.URL.Path, "/v2/o/rollout-demo/manifests/"):
			v := strings.TrimPrefix(r.URL.Path, "/v2/o/rollout-demo/manifests/")
			fmt.Fprintf(w, `{"config":{"digest":"sha256:cfg-%s"}}`, v)
		case strings.HasPrefix(r.URL.Path, "/v2/o/rollout-demo/blobs/sha256:cfg-"):
			v := strings.TrimPrefix(r.URL.Path, "/v2/o/rollout-demo/blobs/sha256:cfg-")
			fmt.Fprintf(w, `{"config":{"Labels":%s}}`, labels[v])
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return NewRegistry(srv.URL)
}

// Intent: What changed lists each release between prod's and dev's versions
// with its note as headline, grouped entries, and files changed with a diff link.
func TestChangesFromAChangelogLabelListsTheReleaseWithItsGroups(t *testing.T) {
	s := &Server{gh: fakeRange(t), reg: fakeReleases(t)}
	app := &AppConfig{Repo: "o/r", SourcePath: "images/app", Image: "ghcr.io/o/rollout-demo"}
	prod := ImageInfo{Version: "1.0.0", Revision: "prodrev"}
	dev, err := s.reg.Info(context.Background(), "o/rollout-demo", "1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	cv := s.changes(context.Background(), app, prod, dev)
	if cv.Error != nil || len(cv.Releases) != 1 || len(cv.Commits) != 0 {
		t.Fatalf("changes = %+v", cv)
	}
	r := cv.Releases[0]
	if r.Version != "1.1.0" || r.Date != "2026-12-23" || r.Note != "Every page now announces the version that served it" {
		t.Errorf("release = %+v", r)
	}
	if len(r.Groups) != 3 || r.Groups[0].Name != "New" || len(r.Groups[0].Entries) != 2 || r.Groups[2].Name != "Maintenance" {
		t.Errorf("groups = %+v", r.Groups)
	}
	// Only files under the app's folder count: main.go, not README.md.
	if r.FilesChanged != 1 || r.Additions != 90 || r.Deletions != 4 || r.DiffURL != "https://github.com/o/r/compare/prodrev...devrev" {
		t.Errorf("diff = %d files +%d -%d %s", r.FilesChanged, r.Additions, r.Deletions, r.DiffURL)
	}
}

func TestChangesWithoutAChangelogLabelFallsBackToCommits(t *testing.T) {
	s := &Server{gh: fakeRange(t), reg: fakeReleases(t)}
	app := &AppConfig{Repo: "o/r", SourcePath: "images/app", Image: "ghcr.io/o/rollout-demo"}
	cv := s.changes(context.Background(), app, ImageInfo{Version: "1.0.0", Revision: "prodrev"}, ImageInfo{Version: "1.1.0", Revision: "devrev"})
	if len(cv.Releases) != 0 || len(cv.Commits) != 7 {
		t.Fatalf("releases %d, commits %d", len(cv.Releases), len(cv.Commits))
	}
}

// Intent: a private repository cannot be compared by the portal, so What
// changed shows the totals the image carries, and says the counts are
// unavailable instead of showing zero when neither source answers (review
// finding on the demo shop).
func TestReleaseTotalsComeFromTheImageWhenGitHubCannotSeeTheRepo(t *testing.T) {
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}))
	t.Cleanup(forbidden.Close)
	s := &Server{gh: NewGitHub(forbidden.URL, "https://github.com"), reg: fakeReleases(t)}
	app := &AppConfig{Repo: "o/r", SourcePath: "internal/web", Image: "ghcr.io/o/rollout-demo"}
	prod := ImageInfo{Version: "1.0.0", Revision: "prodrev"}
	dev := ImageInfo{Version: "1.1.0", Revision: "devrev", Changelog: rolloutDemoSection, DiffStat: "7,312,40"}

	r := s.releases(context.Background(), app, prod, dev)[0]
	if !r.Totals || r.FilesChanged != 7 || r.Additions != 312 || r.Deletions != 40 {
		t.Errorf("labelled totals = %+v", r)
	}
	dev.DiffStat = ""
	r = s.releases(context.Background(), app, prod, dev)[0]
	if r.Totals || r.FilesChanged != 0 || r.DiffURL == "" {
		t.Errorf("unreadable repo without a label = %+v, want no totals and a diff link", r)
	}
	if _, ok := parseDiffStat("7,312"); ok {
		t.Error("a label with two numbers parsed")
	}
}
