package main

import (
	"regexp"
	"strings"
)

// GroupView is one heading of a release's changelog and its entries.
type GroupView struct {
	Name    string   `json:"name"`
	Entries []string `json:"entries"`
}

// ReleaseView is one released version between two environments' builds.
type ReleaseView struct {
	Version string      `json:"version"`
	Date    string      `json:"date,omitempty"` // YYYY-MM-DD, as the changelog writes it
	Note    string      `json:"note,omitempty"`
	Groups  []GroupView `json:"groups"`
	// FilesChanged and the line counts cover only the app's folder. They
	// come from the image's diffstat label, or from GitHub for a public
	// repository; Totals is false when neither could say.
	Totals       bool   `json:"totals"`
	FilesChanged int    `json:"filesChanged"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	DiffURL      string `json:"diffURL,omitempty"`
	// CountedSince is set when the counts also cover earlier releases that
	// have none of their own: the version they are counted from.
	CountedSince string `json:"countedSince,omitempty"`
	// CountedIn names the later release whose counts include this one.
	CountedIn string `json:"countedIn,omitempty"`
}

var (
	changelogHeading = regexp.MustCompile(`^##\s+(\S+)(?:\s+-\s+(\d{4}-\d{2}-\d{2}))?\s*$`)
	semverTag        = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
)

// parseChangelog reads the section cliff.toml writes: "## <version> - <date>",
// then "### <group>" headings each followed by "- <entry>" lines. Lines it
// does not recognise are ignored.
func parseChangelog(section string) (ReleaseView, bool) {
	rel := ReleaseView{Groups: []GroupView{}}
	seen := false
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if m := changelogHeading.FindStringSubmatch(line); m != nil && !seen {
			rel.Version, rel.Date = m[1], m[2]
			seen = true
			continue
		}
		if !seen {
			continue
		}
		switch {
		case strings.HasPrefix(line, "### "):
			rel.Groups = append(rel.Groups, GroupView{Name: strings.TrimSpace(line[4:]), Entries: []string{}})
		case strings.HasPrefix(line, "- ") && len(rel.Groups) > 0:
			g := &rel.Groups[len(rel.Groups)-1]
			g.Entries = append(g.Entries, strings.TrimSpace(line[2:]))
		}
	}
	return rel, seen && rel.Version != ""
}

// parseRelease reads the changelog label of the image tagged version. Labels
// written before the release script added the "## <version>" heading, such as
// the demo shop's 1.0.0, 1.1.0 and 1.2.0 images, hold only the groups; they
// are read as that version's, with no date.
func parseRelease(section, version string) (ReleaseView, bool) {
	if rel, ok := parseChangelog(section); ok {
		return rel, true
	}
	rel, ok := parseChangelog("## " + version + "\n" + section)
	return rel, ok && len(rel.Groups) > 0
}

// semverLess orders MAJOR.MINOR.PATCH strings; ok is false when either is not one.
func semverLess(a, b string) (less, ok bool) {
	ma, mb := semverTag.FindStringSubmatch(a), semverTag.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return false, false
	}
	for i := 1; i <= 3; i++ {
		x, y := atoi(ma[i]), atoi(mb[i])
		if x != y {
			return x < y, true
		}
	}
	return false, true
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

// parseDiffStat reads the diffstat label, "files,additions,deletions".
func parseDiffStat(s string) (DiffStat, bool) {
	parts := strings.Split(strings.TrimSpace(s), ",")
	if len(parts) != 3 {
		return DiffStat{}, false
	}
	var n [3]int
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || strings.Trim(p, "0123456789") != "" {
			return DiffStat{}, false
		}
		n[i] = atoi(p)
	}
	return DiffStat{Files: n[0], Additions: n[1], Deletions: n[2]}, true
}
