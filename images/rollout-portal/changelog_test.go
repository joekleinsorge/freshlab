package main

import (
	"context"
	"encoding/json"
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

// shopWebLabels are the labels published on ghcr.io/joekleinsorge/shop-web.
// The .0 images were released before the release script wrote a version
// heading, and only the .1 images carry a diffstat label.
var shopWebLabels = map[string]map[string]string{
	"1.0.0": {"org.opencontainers.image.version": "1.0.0", "org.opencontainers.image.revision": "rev100",
		"dev.kleinsorge.shop-web.note": "First release: browse, cart and checkout",
		"dev.kleinsorge.changelog":     "### New\n- Server-rendered storefront with cart and checkout"},
	"1.1.0": {"org.opencontainers.image.version": "1.1.0", "org.opencontainers.image.revision": "rev110",
		"dev.kleinsorge.shop-web.note": "New product page",
		"dev.kleinsorge.changelog":     "### Maintenance\n- Update Go module dependencies\n\n### New\n- New product page with large image, perks and quantity form"},
	"1.2.0": {"org.opencontainers.image.version": "1.2.0", "org.opencontainers.image.revision": "rev120",
		"dev.kleinsorge.shop-web.note": "Known bad: 600 ms pages from 70 s",
		"dev.kleinsorge.changelog":     "### New\n- Suggest related products on the product page"},
	"1.0.1": {"org.opencontainers.image.version": "1.0.1", "org.opencontainers.image.revision": "rev101",
		"dev.kleinsorge.shop-web.note": "Dial the API gateway directly and forward synthetic traffic",
		"dev.kleinsorge.changelog":     "## 1.0.1 - 2026-12-27\n\n### Fixed\n- Allow direct gateway dialing and mark synthetic traffic\n- Keep patch release banners readable",
		"dev.kleinsorge.diffstat":      "5,106,9"},
	"1.1.1": {"org.opencontainers.image.version": "1.1.1", "org.opencontainers.image.revision": "rev111",
		"dev.kleinsorge.shop-web.note": "Dial the API gateway directly and forward synthetic traffic",
		"dev.kleinsorge.changelog":     "## 1.1.1 - 2026-12-27\n\n### Fixed\n- Allow direct gateway dialing and mark synthetic traffic\n- Keep patch release banners readable",
		"dev.kleinsorge.diffstat":      "5,106,9"},
	"1.2.1": {"org.opencontainers.image.version": "1.2.1", "org.opencontainers.image.revision": "rev121",
		"dev.kleinsorge.shop-web.note": "Dial the API gateway directly while preserving the demo latency fault",
		"dev.kleinsorge.changelog":     "## 1.2.1 - 2026-12-27\n\n### Fixed\n- Allow direct gateway dialing and mark synthetic traffic\n- Keep patch release banners readable",
		"dev.kleinsorge.diffstat":      "5,106,9"},
}

// taggedRegistry serves repo's tags in the order ghcr.io lists them, each
// tag's labels from labels.
func taggedRegistry(t *testing.T, repo string, tags []string, labels map[string]map[string]string) *Registry {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			_, _ = w.Write([]byte(`{"token":"t","expires_in":300}`))
		case r.URL.Path == "/v2/"+repo+"/tags/list":
			_ = json.NewEncoder(w).Encode(map[string][]string{"tags": tags})
		case strings.HasPrefix(r.URL.Path, "/v2/"+repo+"/manifests/"):
			fmt.Fprintf(w, `{"config":{"digest":"sha256:cfg-%s"}}`, strings.TrimPrefix(r.URL.Path, "/v2/"+repo+"/manifests/"))
		case strings.HasPrefix(r.URL.Path, "/v2/"+repo+"/blobs/sha256:cfg-"):
			l, ok := labels[strings.TrimPrefix(r.URL.Path, "/v2/"+repo+"/blobs/sha256:cfg-")]
			if !ok {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"config": map[string]any{"Labels": l}})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return NewRegistry(srv.URL)
}

// privateGitHub answers every call the way api.github.com answers an
// anonymous client for a private repository.
func privateGitHub(t *testing.T) *GitHub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}))
	t.Cleanup(srv.Close)
	return NewGitHub(srv.URL, "https://github.com")
}

func TestParseReleaseReadsALabelWithoutItsHeadingAsTheTagsRelease(t *testing.T) {
	rel, ok := parseRelease(shopWebLabels["1.1.0"]["dev.kleinsorge.changelog"], "1.1.0")
	if !ok || rel.Version != "1.1.0" || rel.Date != "" || len(rel.Groups) != 2 ||
		rel.Groups[0].Name != "Maintenance" || rel.Groups[1].Name != "New" ||
		rel.Groups[1].Entries[0] != "New product page with large image, perks and quantity form" {
		t.Fatalf("release = %+v ok=%v", rel, ok)
	}
	if rel, ok := parseRelease(rolloutDemoSection, "9.9.9"); !ok || rel.Version != "1.1.0" || rel.Date != "2026-12-23" {
		t.Errorf("a section with its heading keeps the heading's version and date: %+v", rel)
	}
	if _, ok := parseRelease("not a changelog", "1.1.0"); ok {
		t.Error("text with no groups parsed as a release")
	}
}

// Intent: during a demo shop canary from 1.0.1 to 1.1.1 or from 1.1.1 to
// 1.2.1, What changed lists the releases with file and line counts instead of
// Unknown. The repository is private, so GitHub answers 404, and the .0
// release between carries neither a version heading nor a diffstat label.
func TestShopCanaryListsEachReleaseAndCountsTheUnlabelledOneInTheNext(t *testing.T) {
	tags := []string{"1.0.0", "1.1.0", "1.2.0", "1.0.1", "1.1.1", "1.2.1"}
	s := &Server{gh: privateGitHub(t), reg: taggedRegistry(t, "joekleinsorge/shop-web", tags, shopWebLabels)}
	app := &AppConfig{Repo: "joekleinsorge/demo-shop", SourcePath: "internal/web", Image: "ghcr.io/joekleinsorge/shop-web"}
	for _, tc := range []struct{ base, head, between, note string }{
		{"1.0.1", "1.1.1", "1.1.0", "New product page"},
		{"1.1.1", "1.2.1", "1.2.0", "Known bad: 600 ms pages from 70 s"},
	} {
		base, err := s.reg.Info(context.Background(), "joekleinsorge/shop-web", tc.base)
		if err != nil {
			t.Fatal(err)
		}
		head, err := s.reg.Info(context.Background(), "joekleinsorge/shop-web", tc.head)
		if err != nil {
			t.Fatal(err)
		}
		cv := s.changes(context.Background(), app, base, head)
		if cv.Error != nil || len(cv.Releases) != 2 {
			t.Fatalf("%s to %s: changes = %+v", tc.base, tc.head, cv)
		}
		newer, older := cv.Releases[0], cv.Releases[1]
		if newer.Version != tc.head || newer.Date != "2026-12-27" || !newer.Totals ||
			newer.FilesChanged != 5 || newer.Additions != 106 || newer.Deletions != 9 ||
			newer.CountedSince != tc.base || newer.CountedIn != "" ||
			newer.DiffURL != "https://github.com/joekleinsorge/demo-shop/compare/"+base.Revision+"..."+head.Revision {
			t.Errorf("%s to %s: newer release = %+v", tc.base, tc.head, newer)
		}
		if older.Version != tc.between || older.Note != tc.note || len(older.Groups) == 0 || older.Totals ||
			older.CountedIn != tc.head || older.CountedSince != "" ||
			older.DiffURL != "https://github.com/joekleinsorge/demo-shop/compare/"+base.Revision+"...rev"+strings.ReplaceAll(tc.between, ".", "") {
			t.Errorf("%s to %s: release between = %+v", tc.base, tc.head, older)
		}
	}
}

// A release with no counts is credited to the next one only when that one
// has counts; when the newest has none either, every release says so.
func TestReleasesWithoutAnyCountsAreNotCreditedToEachOther(t *testing.T) {
	labels := map[string]map[string]string{}
	for v, l := range shopWebLabels {
		labels[v] = map[string]string{}
		for k, val := range l {
			if k != "dev.kleinsorge.diffstat" {
				labels[v][k] = val
			}
		}
	}
	tags := []string{"1.0.0", "1.1.0", "1.0.1", "1.1.1"}
	s := &Server{gh: privateGitHub(t), reg: taggedRegistry(t, "joekleinsorge/shop-web", tags, labels)}
	app := &AppConfig{Repo: "joekleinsorge/demo-shop", SourcePath: "internal/web", Image: "ghcr.io/joekleinsorge/shop-web"}
	head, err := s.reg.Info(context.Background(), "joekleinsorge/shop-web", "1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	rels := s.releases(context.Background(), app, ImageInfo{Version: "1.0.1", Revision: "rev101"}, head)
	if len(rels) != 2 {
		t.Fatalf("releases = %+v", rels)
	}
	for _, r := range rels {
		if r.Totals || r.CountedIn != "" || r.CountedSince != "" {
			t.Errorf("release %s = %+v, want no counts and no credit", r.Version, r)
		}
	}
}

// A public repository's releases are each counted by GitHub, so a release
// without a heading or a diffstat label still gets counts of its own.
func TestPublicReleaseWithoutItsHeadingIsCountedOnItsOwn(t *testing.T) {
	labels := map[string]map[string]string{
		"1.0.0": {"org.opencontainers.image.version": "1.0.0", "org.opencontainers.image.revision": "prodrev"},
		"1.0.5": {"org.opencontainers.image.version": "1.0.5", "org.opencontainers.image.revision": "midrev",
			"dev.kleinsorge.changelog": "### Fixed\n- Retry on 429"},
		"1.1.0": {"org.opencontainers.image.version": "1.1.0", "org.opencontainers.image.revision": "devrev",
			"dev.kleinsorge.changelog": rolloutDemoSection},
	}
	s := &Server{gh: fakeRange(t), reg: taggedRegistry(t, "o/rollout-demo", []string{"1.0.0", "1.0.5", "1.1.0"}, labels)}
	app := &AppConfig{Repo: "o/r", SourcePath: "images/app", Image: "ghcr.io/o/rollout-demo"}
	head, err := s.reg.Info(context.Background(), "o/rollout-demo", "1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	rels := s.releases(context.Background(), app, ImageInfo{Version: "1.0.0", Revision: "prodrev"}, head)
	if len(rels) != 2 || rels[1].Version != "1.0.5" || rels[1].Groups[0].Name != "Fixed" {
		t.Fatalf("releases = %+v", rels)
	}
	for _, r := range rels {
		if !r.Totals || r.FilesChanged != 1 || r.CountedIn != "" || r.CountedSince != "" {
			t.Errorf("release %s = %+v, want its own counts", r.Version, r)
		}
	}
	if rels[0].DiffURL != "https://github.com/o/r/compare/midrev...devrev" {
		t.Errorf("1.1.0 diff = %s, want it from 1.0.5", rels[0].DiffURL)
	}
}
