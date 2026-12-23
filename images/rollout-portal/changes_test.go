package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGitHub answers the two calls the page makes, in the shapes the public
// API returns. prodRev..devRev holds three commits; only two touch the app.
func fakeGitHub(t *testing.T, calls *atomic.Int32, status int) *GitHub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if status != 200 {
			if status == 403 {
				w.Header().Set("X-RateLimit-Remaining", "0")
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded for 203.0.113.9."}`))
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/compare/prodrev...devrev"):
			_, _ = w.Write([]byte(`{"status":"ahead","ahead_by":3,"commits":[{"sha":"c3c3c3c3c3c3"},{"sha":"b2b2b2b2b2b2"},{"sha":"a1a1a1a1a1a1"}]}`))
		case r.URL.Path == "/repos/o/r/commits":
			if r.URL.Query().Get("path") != "images/app" || r.URL.Query().Get("sha") != "devrev" {
				t.Errorf("commit query = %s", r.URL.RawQuery)
			}
			// Newest first; "9f9f..." is older than prodrev, so it is outside the comparison.
			_, _ = w.Write([]byte(`[
			  {"sha":"c3c3c3c3c3c3","html_url":"https://github.com/o/r/commit/c3c3c3c3c3c3","commit":{"message":"feat(app): show the serving version\n\nbody","author":{"date":"2026-12-17T10:00:00Z"}}},
			  {"sha":"a1a1a1a1a1a1","html_url":"https://github.com/o/r/commit/a1a1a1a1a1a1","commit":{"message":"fix(app): retry on 429","author":{"date":"2026-12-15T10:00:00Z"}}},
			  {"sha":"9f9f9f9f9f9f","html_url":"https://github.com/o/r/commit/9f9f9f9f9f9f","commit":{"message":"chore(app): older","author":{"date":"2026-12-01T10:00:00Z"}}}]`))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return NewGitHub(srv.URL, "https://github.com")
}

// Intent: "What changed: commits touching the app's source folder between
// prod's and dev's image commits ... GitHub's public API, cached".
func TestChangesAreTheAppsCommitsBetweenTwoBuildsAndAreCached(t *testing.T) {
	var calls atomic.Int32
	gh := fakeGitHub(t, &calls, 200)
	got, err := gh.Changes(context.Background(), "o/r", "images/app", "prodrev", "devrev")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].SHA != "c3c3c3c" || got[0].Subject != "feat(app): show the serving version" ||
		got[1].SHA != "a1a1a1a" || got[1].URL != "https://github.com/o/r/commit/a1a1a1a1a1a1" ||
		!got[0].Date.Equal(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("commits = %+v", got)
	}
	for range 5 {
		if _, err := gh.Changes(context.Background(), "o/r", "images/app", "prodrev", "devrev"); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("GitHub was asked %d times for one pair of builds, want 2 (compare and list)", calls.Load())
	}
}

func TestChangesFailureKeepsTheRawErrorAndLinksToTheComparison(t *testing.T) {
	var calls atomic.Int32
	s := &Server{gh: fakeGitHub(t, &calls, 403)}
	app := &AppConfig{Repo: "o/r", SourcePath: "images/app"}
	cv := s.changes(context.Background(), app, ImageInfo{Revision: "prodrev"}, ImageInfo{Revision: "devrev"})
	if cv.Error == nil || cv.Error.Headline != "The list of changes could not be loaded." ||
		!strings.Contains(cv.Error.Detail, "rate limit is used up") {
		t.Fatalf("error = %+v", cv.Error)
	}
	if cv.CompareURL != "https://github.com/o/r/compare/prodrev...devrev" || len(cv.Commits) != 0 {
		t.Errorf("changes = %+v", cv)
	}
	// A failure is remembered briefly, so a limited API is not hammered.
	s.changes(context.Background(), app, ImageInfo{Revision: "prodrev"}, ImageInfo{Revision: "devrev"})
	if calls.Load() != 1 {
		t.Errorf("a failed lookup was retried at once: %d calls", calls.Load())
	}
}

func TestChangesWithoutCommitLabelsSaysSo(t *testing.T) {
	s := &Server{gh: NewGitHub("http://unused", "https://github.com")}
	cv := s.changes(context.Background(), &AppConfig{Repo: "o/r"}, ImageInfo{}, ImageInfo{Revision: "devrev"})
	if cv.Error == nil || !strings.Contains(cv.Error.Headline, "do not say which commit") {
		t.Errorf("changes = %+v", cv)
	}
}

// fakeRegistry serves one image the way ghcr.io does: an index of an
// attestation and a runnable manifest, then the config blob with the labels.
func fakeRegistry(t *testing.T, hits *atomic.Int32) *Registry {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:o/app:pull" {
				t.Errorf("token scope = %q", r.URL.Query().Get("scope"))
			}
			_, _ = w.Write([]byte(`{"token":"t","expires_in":300}`))
		case r.Header.Get("Authorization") != "Bearer t":
			w.WriteHeader(401)
		case r.URL.Path == "/v2/o/app/manifests/sha256:index":
			_, _ = w.Write([]byte(`{"manifests":[
			  {"digest":"sha256:attest","annotations":{"vnd.docker.reference.type":"attestation-manifest"},"platform":{"architecture":"unknown","os":"unknown"}},
			  {"digest":"sha256:image","platform":{"architecture":"amd64","os":"linux"}}]}`))
		case r.URL.Path == "/v2/o/app/manifests/sha256:image":
			_, _ = w.Write([]byte(`{"config":{"digest":"sha256:config"}}`))
		case r.URL.Path == "/v2/o/app/blobs/sha256:config":
			_, _ = w.Write([]byte(`{"config":{"Labels":{"org.opencontainers.image.version":"1.1.0","org.opencontainers.image.revision":"devrev"}}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return NewRegistry(srv.URL)
}

// Intent: the revision comes "from each image's
// org.opencontainers.image.revision label (once per digest)".
func TestImageLabelsAreReadOncePerDigest(t *testing.T) {
	var hits atomic.Int32
	reg := fakeRegistry(t, &hits)
	for range 4 {
		info, err := reg.Info(context.Background(), "o/app", "sha256:index")
		if err != nil {
			t.Fatal(err)
		}
		if info.Version != "1.1.0" || info.Revision != "devrev" {
			t.Fatalf("info = %+v", info)
		}
	}
	if hits.Load() != 4 {
		t.Errorf("registry hit %d times for one digest, want 4 (token, index, manifest, config)", hits.Load())
	}
	if _, err := reg.Info(context.Background(), "o/app", "sha256:missing"); err == nil {
		t.Error("a missing image was not an error")
	}
}
